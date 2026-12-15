package wikiwrite

// 작업 E — 지식 봇의 안전한 쓰기.
//
// B의 재현 테스트(duplicate_repro_test.go)는 요청 ID 없이 같은 Proposal을 보낸다.
// 여기서는 실제 경로처럼 RequestID(Slack event_id)를 실어서, G0에서 정한 일곱 조건을
// 하나씩 검증한다. 가짜 GitHub는 B의 fakeGH를 그대로 쓰고, 특정 지점의 실패만
// 앞단(intercept)에서 끼워 넣는다. 외부로 나가는 호출은 없다.
//
//	go test ./internal/wikiwrite/ -run 'TestE_' -v

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// intercept returns true when it has answered the request itself.
type intercept func(w http.ResponseWriter, req *http.Request) bool

func (f *fakeGH) clientWith(t *testing.T, cfg Config, in intercept) *Client {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if in != nil && in(w, req) {
			f.mu.Lock()
			f.calls = append(f.calls, req.Method+" "+strings.TrimPrefix(req.URL.Path, "/repos/o/wiki/")+" (intercepted)")
			f.mu.Unlock()
			return
		}
		f.handle(w, req)
	}))
	t.Cleanup(srv.Close)
	if cfg.Owner == "" {
		cfg = Config{Owner: "o", Repo: "wiki", Base: "main", Token: "WRITE-TOKEN", Environment: cfg.Environment, DryRun: cfg.DryRun}
	}
	c := New(cfg)
	c.api = srv.URL
	return c
}

// mark returns the index to pass to writesSince.
func (f *fakeGH) mark() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// writesSince lists the non-GET calls made after mark.
func (f *fakeGH) writesSince(mark int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls[mark:] {
		if !strings.HasPrefix(c, "GET ") {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeGH) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// cut closes the connection without a response.
func cut(t *testing.T, w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		t.Fatal("test server cannot hijack")
	}
	if conn, _, err := hj.Hijack(); err == nil {
		_ = conn.Close()
	}
}

func request(id string) Proposal {
	p := sameRequest()
	p.RequestID = id
	return p
}

func noNumberedBranch(t *testing.T, branches []string) {
	t.Helper()
	for _, b := range branches {
		for _, n := range []string{"-2", "-3", "-4", "-5"} {
			if strings.HasSuffix(b, n) {
				t.Errorf("numbered branch %q", b)
			}
		}
	}
}

func outcomeOf(err error) Outcome {
	var we *WriteError
	if errors.As(err, &we) {
		return we.Outcome
	}
	return ""
}

// ---- 1. 동일 요청 재전달 ----

func TestE_RedeliveredRequestReturnsTheSamePR(t *testing.T) {
	f := newFakeGH(t)
	c := f.client(t)
	ctx := context.Background()

	first, err := c.Propose(ctx, request("Ev0E0001"))
	if err != nil {
		t.Fatal(err)
	}
	if first.Outcome != OutcomeApplied {
		t.Errorf("first outcome = %q; want applied", first.Outcome)
	}
	if !strings.HasPrefix(first.Branch, wantBranch+"-") || len(first.Branch) != len(wantBranch)+9 {
		t.Errorf("branch = %q; want %s-<8 hex of the key>", first.Branch, wantBranch)
	}

	m := f.mark()
	second, err := c.Propose(ctx, request("Ev0E0001"))
	if err != nil {
		t.Fatal(err)
	}
	if w := f.writesSince(m); len(w) != 0 {
		t.Errorf("redelivery wrote to GitHub: %v", w)
	}
	if second.Outcome != OutcomeDuplicate || second.Number != first.Number || second.Branch != first.Branch {
		t.Errorf("redelivery = %+v; want duplicate of #%d on %s", second, first.Number, first.Branch)
	}
	got := f.logTally(t)
	if len(got.Branches) != 1 || got.PRs != 1 {
		t.Errorf("tally = %+v; want 1 branch, 1 PR", got)
	}
}

// ---- 2. 동시 실행 ----

func TestE_ConcurrentDeliveriesLeaveOneBranchAndOnePR(t *testing.T) {
	const n = 5
	f := newFakeGH(t)
	f.gate(n)
	c := f.client(t)

	var wg sync.WaitGroup
	results := make([]Result, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = c.Propose(context.Background(), request("Ev0E0002"))
		}(i)
	}
	wg.Wait()
	got := f.logTally(t)

	if len(got.Branches) != 1 || got.PRs != 1 {
		t.Errorf("%d concurrent deliveries left %d branches %v and %d PRs; want 1 and 1", n, len(got.Branches), got.Branches, got.PRs)
	}
	noNumberedBranch(t, got.Branches)
	applied := 0
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			// Losing a race may end unknown, never as a conflict or a definite failure.
			if !errors.Is(errs[i], ErrOutcomeUnknown) {
				t.Errorf("worker %d: %v; only outcome_unknown is acceptable for a lost race", i, errs[i])
			}
			continue
		}
		if results[i].Number != f.prs[0].Number {
			t.Errorf("worker %d answered PR #%d; the only PR is #%d", i, results[i].Number, f.prs[0].Number)
		}
		if results[i].Outcome == OutcomeApplied {
			applied++
		}
	}
	if applied > 1 {
		t.Errorf("%d workers reported applied; at most one write can have been the one that applied", applied)
	}
}

// ---- 3. 브랜치 생성 직후 실패 → 기존 브랜치 복구 ----

func TestE_StopAfterBranchResumesTheSameBranch(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		wantCode string
	}{
		{"5xx is unknown", http.StatusBadGateway, CodeOutcomeUnknown},
		{"4xx is a definite failure", http.StatusForbidden, CodeFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeGH(t)
			var failNext atomic.Int32
			failNext.Store(1)
			c := f.clientWith(t, Config{}, func(w http.ResponseWriter, req *http.Request) bool {
				if req.Method == http.MethodPut && failNext.Add(-1) >= 0 {
					writeJSON(w, tc.status, map[string]string{"message": "nope"})
					return true
				}
				return false
			})
			ctx := context.Background()

			res, err := c.Propose(ctx, request("Ev0E0003"))
			var we *WriteError
			if !errors.As(err, &we) || we.Code != tc.wantCode {
				t.Fatalf("first run err = %v; want code %s", err, tc.wantCode)
			}
			if res.Outcome == OutcomeApplied || res.Number != 0 {
				t.Errorf("a stopped run reported %+v", res)
			}

			second, err := c.Propose(ctx, request("Ev0E0003"))
			if err != nil {
				t.Fatalf("retry: %v", err)
			}
			got := f.logTally(t)
			if second.Branch != res.Branch || len(got.Branches) != 1 || got.PRs != 1 {
				t.Errorf("retry = %+v, tally %+v; want the first branch resumed, 1 branch, 1 PR", second, got)
			}
			noNumberedBranch(t, got.Branches)
		})
	}
}

// The last checkpoint is the last file whose bytes are already on the branch.
// A resumed run does not write it again.
func TestE_ResumeSkipsFilesAlreadyWritten(t *testing.T) {
	f := newFakeGH(t)
	var puts atomic.Int32
	c := f.clientWith(t, Config{}, func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method == http.MethodPut {
			if puts.Add(1) == 2 { // first file lands, second does not
				writeJSON(w, http.StatusBadGateway, map[string]string{"message": "Bad Gateway"})
				return true
			}
		}
		return false
	})
	ctx := context.Background()

	if _, err := c.Propose(ctx, request("Ev0E0004")); !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("first run err = %v; want outcome_unknown", err)
	}
	m := f.mark()
	if _, err := c.Propose(ctx, request("Ev0E0004")); err != nil {
		t.Fatalf("retry: %v", err)
	}
	w := f.writesSince(m)
	want := []string{"POST git/refs", "PUT contents/topics/cs/README.md", "POST pulls"}
	if strings.Join(w, ",") != strings.Join(want, ",") {
		t.Errorf("retry writes = %v; want %v (grpc.md was already there)", w, want)
	}
	if got := f.logTally(t); got.Commits != 2 || got.PRs != 1 {
		t.Errorf("tally = %+v; want 2 commits, 1 PR", got)
	}
}

// ---- 4. PR 생성 후 응답 유실 ----

func TestE_LostPRResponseIsUnknownAndTheRetryFindsThePR(t *testing.T) {
	f := newFakeGH(t)
	f.dropPRResponses = 1
	c := f.client(t)
	ctx := context.Background()

	res, err := c.Propose(ctx, request("Ev0E0005"))
	if !errors.Is(err, ErrOutcomeUnknown) || outcomeOf(err) != OutcomeUnknown {
		t.Fatalf("lost response err = %v; want outcome_unknown", err)
	}
	if errors.Is(err, ErrConflict) || strings.Contains(err.Error(), "PR을 열지 못했어요") {
		t.Errorf("lost response reported as something it is not: %v", err)
	}
	if res.Outcome == OutcomeApplied || res.Number != 0 {
		t.Errorf("lost response reported as success: %+v", res)
	}
	if n := f.count("POST pulls"); n != 1 {
		t.Errorf("POST pulls sent %d times in the run that lost the answer; want 1 (no resend)", n)
	}

	m := f.mark()
	second, err := c.Propose(ctx, request("Ev0E0005"))
	if err != nil {
		t.Fatal(err)
	}
	if w := f.writesSince(m); len(w) != 0 {
		t.Errorf("retry wrote %v; the PR was already there", w)
	}
	if second.Outcome != OutcomeDuplicate || second.Number != f.prs[0].Number {
		t.Errorf("retry = %+v; want duplicate of #%d", second, f.prs[0].Number)
	}
}

// ---- 5. 같은 키에 다른 내용 → 충돌 ----

func TestE_SameKeyDifferentContentIsAConflict(t *testing.T) {
	changed := func() Proposal {
		p := request("Ev0E0006")
		p.Files[0].Content += "\n다른 내용\n"
		return p
	}

	t.Run("after the PR is open", func(t *testing.T) {
		f := newFakeGH(t)
		c := f.client(t)
		ctx := context.Background()
		if _, err := c.Propose(ctx, request("Ev0E0006")); err != nil {
			t.Fatal(err)
		}
		m := f.mark()
		res, err := c.Propose(ctx, changed())
		if !errors.Is(err, ErrConflict) || outcomeOf(err) != OutcomeConflict {
			t.Fatalf("err = %v; want conflict", err)
		}
		if w := f.writesSince(m); len(w) != 0 {
			t.Errorf("conflict still wrote %v", w)
		}
		if res.Number != 0 || res.Outcome != "" {
			t.Errorf("conflict returned a result: %+v", res)
		}
	})

	t.Run("on a branch left without a PR", func(t *testing.T) {
		f := newFakeGH(t)
		var puts atomic.Int32
		c := f.clientWith(t, Config{}, func(w http.ResponseWriter, req *http.Request) bool {
			if req.Method == http.MethodPut {
				if puts.Add(1) == 2 {
					writeJSON(w, http.StatusBadGateway, map[string]string{"message": "Bad Gateway"})
					return true
				}
			}
			return false
		})
		ctx := context.Background()
		_, _ = c.Propose(ctx, request("Ev0E0006"))
		m := f.mark()
		if _, err := c.Propose(ctx, changed()); !errors.Is(err, ErrConflict) {
			t.Fatalf("err = %v; want conflict", err)
		}
		for _, w := range f.writesSince(m) {
			if w != "POST git/refs" { // the 422 that tells us the branch exists
				t.Errorf("conflict still wrote %v", w)
			}
		}
	})

	t.Run("a PR on the branch that this bot cannot vouch for", func(t *testing.T) {
		f := newFakeGH(t)
		c := f.client(t)
		pl, err := c.Plan(request("Ev0E0006"))
		if err != nil {
			t.Fatal(err)
		}
		f.prs = append(f.prs, fakePR{Number: 7, Head: pl.Branch, State: "open", Body: "사람이 연 PR"})
		if _, err := c.Propose(context.Background(), request("Ev0E0006")); !errors.Is(err, ErrConflict) {
			t.Fatalf("err = %v; want conflict", err)
		}
		if got := f.tally(); got.PRs != 1 || len(got.Branches) != 0 {
			t.Errorf("tally = %+v; nothing should have been written", got)
		}
	})

	// The hash covers the approved paths and bytes, not the PR's prose.
	t.Run("a reworded PR description is still the same write", func(t *testing.T) {
		f := newFakeGH(t)
		c := f.client(t)
		ctx := context.Background()
		if _, err := c.Propose(ctx, request("Ev0E0006")); err != nil {
			t.Fatal(err)
		}
		p := request("Ev0E0006")
		p.Title, p.Body = "다른 제목", "다른 설명"
		res, err := c.Propose(ctx, p)
		if err != nil || res.Outcome != OutcomeDuplicate {
			t.Errorf("res = %+v, err = %v; want duplicate", res, err)
		}
	})
}

// ---- 6. 별개의 신규 요청은 독립 ----

func TestE_SeparateRequestsAreIndependent(t *testing.T) {
	f := newFakeGH(t)
	c := f.client(t)
	ctx := context.Background()

	a, err := c.Propose(ctx, request("Ev0E00A"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.Propose(ctx, request("Ev0E00B"))
	if err != nil {
		t.Fatal(err)
	}
	if a.Outcome != OutcomeApplied || b.Outcome != OutcomeApplied {
		t.Errorf("outcomes = %q, %q; two separate requests are each applied", a.Outcome, b.Outcome)
	}
	if a.Branch == b.Branch || a.Number == b.Number || a.Key == b.Key {
		t.Errorf("separate requests share a branch, PR or key: %+v / %+v", a, b)
	}
	got := f.logTally(t)
	if len(got.Branches) != 2 || got.PRs != 2 {
		t.Errorf("tally = %+v; want 2 branches, 2 PRs", got)
	}
	noNumberedBranch(t, got.Branches)

	// And A redelivered after B still finds A's own PR.
	again, err := c.Propose(ctx, request("Ev0E00A"))
	if err != nil || again.Outcome != OutcomeDuplicate || again.Number != a.Number {
		t.Errorf("A redelivered = %+v, %v; want duplicate of #%d", again, err, a.Number)
	}
}

func TestE_KeyCoversEnvironmentRequestActionAndTarget(t *testing.T) {
	base := writeKey("personal", "Ev1", action, "topics/cs/grpc.md")
	for name, k := range map[string]string{
		"environment": writeKey("work", "Ev1", action, "topics/cs/grpc.md"),
		"request":     writeKey("personal", "Ev2", action, "topics/cs/grpc.md"),
		"action":      writeKey("personal", "Ev1", "other", "topics/cs/grpc.md"),
		"target":      writeKey("personal", "Ev1", action, "topics/cs/http.md"),
	} {
		if k == base {
			t.Errorf("changing the %s did not change the key", name)
		}
	}
	if base != writeKey("personal", "Ev1", action, "topics/cs/grpc.md") {
		t.Error("key is not stable")
	}
	if len(base) != 32 {
		t.Errorf("key %q is not 32 hex", base)
	}
}

// ---- 7. 결과 불명은 성공으로도 확정 실패로도 보고하지 않는다 ----

func TestE_UncertainWritesAreUnknownAndNotResent(t *testing.T) {
	cases := []struct {
		name   string
		method string
		path   string
		apply  bool // let the fake apply the write before the answer is lost
		status int  // 0 = cut the connection
	}{
		{"branch create, connection cut", http.MethodPost, "git/refs", false, 0},
		{"branch create, 503", http.MethodPost, "git/refs", false, 503},
		{"file write, connection cut after apply", http.MethodPut, "contents/", true, 0},
		{"file write, 500", http.MethodPut, "contents/", false, 500},
		{"PR create, 502", http.MethodPost, "pulls", false, 502},
		{"PR create, connection cut after apply", http.MethodPost, "pulls", true, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeGH(t)
			if tc.apply && tc.path == "pulls" {
				f.dropPRResponses = 1
			}
			var hits atomic.Int32
			c := f.clientWith(t, Config{}, func(w http.ResponseWriter, req *http.Request) bool {
				p := strings.TrimPrefix(req.URL.Path, "/repos/o/wiki/")
				if req.Method != tc.method || !strings.HasPrefix(p, tc.path) {
					return false
				}
				if hits.Add(1) > 1 || (tc.apply && tc.path == "pulls") {
					return false
				}
				if tc.apply {
					rec := httptest.NewRecorder()
					f.handle(rec, req) // applied on the server …
					cut(t, w)          // … and the answer never arrives
					return true
				}
				if tc.status == 0 {
					cut(t, w)
				} else {
					writeJSON(w, tc.status, map[string]string{"message": "server error"})
				}
				return true
			})

			res, err := c.Propose(context.Background(), request("Ev0E0007"))
			if !errors.Is(err, ErrOutcomeUnknown) || outcomeOf(err) != OutcomeUnknown {
				t.Fatalf("err = %v; want outcome_unknown", err)
			}
			if res.Outcome == OutcomeApplied || res.Outcome == OutcomeDuplicate || res.Number != 0 {
				t.Errorf("uncertain write reported as success: %+v", res)
			}
			if n := hits.Load(); n != 1 {
				t.Errorf("the uncertain write was sent %d times; want 1", n)
			}
			var we *WriteError
			if errors.As(err, &we) && strings.Contains(we.Code, " ") {
				t.Errorf("error code %q is not a classification code", we.Code)
			}
		})
	}
}

// A closed PR for this request is reported as it is; it is not reopened or replaced.
func TestE_ClosedPRIsNotReopenedOrReplaced(t *testing.T) {
	f := newFakeGH(t)
	c := f.client(t)
	ctx := context.Background()
	first, err := c.Propose(ctx, request("Ev0E0008"))
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.prs[0].State = "closed"
	f.mu.Unlock()

	m := f.mark()
	res, err := c.Propose(ctx, request("Ev0E0008"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeDuplicate || res.State != "closed" || res.Number != first.Number {
		t.Errorf("res = %+v; want duplicate of closed #%d", res, first.Number)
	}
	if w := f.writesSince(m); len(w) != 0 {
		t.Errorf("closed PR triggered writes: %v", w)
	}
}

// ---- 모의 실행 ----

func TestE_DryRunReturnsOnlyThePlan(t *testing.T) {
	f := newFakeGH(t)
	c := f.clientWith(t, Config{Owner: "o", Repo: "wiki", DryRun: true}, nil) // no token
	if !c.Enabled() {
		t.Fatal("a dry-run client needs no token")
	}
	ctx := context.Background()
	a, err := c.Propose(ctx, request("Ev0E0009"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.Propose(ctx, request("Ev0E0009"))
	if err != nil {
		t.Fatal(err)
	}
	if a.Outcome != OutcomePlanned || b.Outcome != OutcomePlanned {
		t.Errorf("outcomes = %q, %q; want planned every time", a.Outcome, b.Outcome)
	}
	if a.Branch != b.Branch || a.Key != b.Key || len(a.Files) != 2 {
		t.Errorf("plans differ or are incomplete: %+v / %+v", a, b)
	}
	if n := f.mark(); n != 0 {
		t.Errorf("dry run made %d requests; want 0: %v", n, f.calls)
	}
}

// The target is part of the key, so it must be one of the files written.
func TestE_TargetMustBeAFileOfTheProposal(t *testing.T) {
	f := newFakeGH(t)
	c := f.client(t)
	p := request("Ev0E0010")
	p.Slug = "topics/cs/other.md"
	if _, err := c.Propose(context.Background(), p); err == nil {
		t.Fatal("a target outside the file list was accepted")
	}
	if n := f.mark(); n != 0 {
		t.Errorf("refused input still hit GitHub: %v", f.calls)
	}
}
