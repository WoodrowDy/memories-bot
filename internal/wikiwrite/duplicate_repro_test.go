package wikiwrite

// 작업 B — 기존 PR 생성 중복 재현.
//
// 이 파일은 고치지 않고 재현만 한다. 아래 테스트 중 이름이 TestB_Repro_로 시작하는
// 것들은 "있어야 할 동작"을 단언하므로 지금 코드에서는 실패한다. 실패한 채로 E에게
// 넘기고, 실패 상태로 기본 브랜치에 합치지 않는다 (B-task.md 완료 조건).
// TestB_Current_로 시작하는 것들은 지금 동작을 그대로 고정하는 통과 테스트다.
//
// 재현 명령:
//
//	go test ./internal/wikiwrite/ -run 'TestB_' -v
//
// 한 "요청"은 같은 Slack 이벤트 하나다. 테스트마다 그 요청 하나가 몇 개의 브랜치,
// 파일 커밋, PR을 남겼는지 t.Logf로 찍는다 ("요청 결과: 브랜치 N / 커밋 N / PR N").
//
// 가짜 GitHub(fakeGH)는 브랜치·파일·PR을 실제로 쌓아 두고, 기존 브랜치 조회와
// 열린 PR 조회(GET pulls?head=)에도 답한다. E가 "POST 전에 먼저 확인한다"
// (AGENTS.md)를 구현해도 이 가짜 서버 그대로 검증할 수 있게 하려는 것이다.

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WoodrowDy/memories-wiki-bot/internal/jobs"
	"github.com/WoodrowDy/memories-wiki-bot/internal/slackevents"
)

type fakePR struct {
	Number int
	Head   string
	State  string
	Body   string
}

// fakeGH is a stateful stand-in for the GitHub REST API. It only ever talks to
// httptest; nothing leaves the process.
type fakeGH struct {
	t *testing.T

	mu      sync.Mutex
	refs    map[string]bool              // branch name (without refs/heads/) → exists
	files   map[string]map[string]bool   // branch → path → exists
	blobs   map[string]map[string]string // branch → path → git blob sha of the stored bytes (E: as GitHub reports it)
	commits map[string]int               // branch → number of PUT contents that succeeded
	prs     []fakePR
	calls   []string

	// failPuts makes the next N PUT contents calls fail with 502, after the
	// branch already exists — "the run stopped right after the branch was made".
	failPuts int
	// dropPRResponses makes the next N POST pulls calls create the PR and then
	// cut the connection before any response — "PR opened, answer lost".
	dropPRResponses int

	// baseGate, when set, holds every GET of the base ref until gateN callers
	// have arrived, so concurrent Propose calls really overlap.
	gateN    int
	gateSeen int
	baseGate chan struct{}
}

func newFakeGH(t *testing.T) *fakeGH {
	return &fakeGH{
		t:       t,
		refs:    map[string]bool{},
		files:   map[string]map[string]bool{},
		blobs:   map[string]map[string]string{},
		commits: map[string]int{},
	}
}

func (f *fakeGH) gate(n int) {
	f.gateN = n
	f.baseGate = make(chan struct{})
}

func (f *fakeGH) client(t *testing.T) *Client {
	srv := httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(srv.Close)
	c := New(Config{Owner: "o", Repo: "wiki", Base: "main", Token: "WRITE-TOKEN"})
	c.api = srv.URL
	return c
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeGH) handle(w http.ResponseWriter, req *http.Request) {
	p := strings.TrimPrefix(req.URL.Path, "/repos/o/wiki/")

	var body map[string]any
	if b, _ := io.ReadAll(req.Body); len(b) > 0 {
		_ = json.Unmarshal(b, &body)
	}

	// The base-ref gate must be waited on without holding mu.
	if req.Method == http.MethodGet && p == "git/ref/heads/main" && f.baseGate != nil {
		f.mu.Lock()
		f.gateSeen++
		if f.gateSeen == f.gateN {
			close(f.baseGate)
		}
		f.mu.Unlock()
		select {
		case <-f.baseGate:
		case <-time.After(3 * time.Second):
			f.t.Errorf("concurrency gate: only %d of %d callers arrived", f.gateSeen, f.gateN)
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req.Method+" "+p)

	switch {
	case req.Method == http.MethodGet && p == "git/ref/heads/main":
		writeJSON(w, 200, map[string]any{"object": map[string]string{"sha": "BASESHA"}})

	case req.Method == http.MethodGet && strings.HasPrefix(p, "git/ref/heads/"):
		name := strings.TrimPrefix(p, "git/ref/heads/")
		if !f.refs[name] {
			writeJSON(w, 404, map[string]string{"message": "Not Found"})
			return
		}
		writeJSON(w, 200, map[string]any{"ref": "refs/heads/" + name,
			"object": map[string]string{"sha": "BRANCHSHA"}})

	case req.Method == http.MethodPost && p == "git/refs":
		ref, _ := body["ref"].(string)
		name := strings.TrimPrefix(ref, "refs/heads/")
		if !strings.HasPrefix(name, BranchPrefix) {
			f.t.Errorf("branch outside bot/: %q", ref)
		}
		if f.refs[name] {
			writeJSON(w, 422, map[string]string{"message": "Reference already exists"})
			return
		}
		f.refs[name] = true
		writeJSON(w, 201, map[string]string{"ref": ref})

	case req.Method == http.MethodGet && strings.HasPrefix(p, "contents/"):
		path := strings.TrimPrefix(p, "contents/")
		ref := req.URL.Query().Get("ref")
		if !f.files[ref][path] {
			writeJSON(w, 404, map[string]string{"message": "Not Found"})
			return
		}
		writeJSON(w, 200, map[string]string{"sha": f.blobs[ref][path]})

	case req.Method == http.MethodPut && strings.HasPrefix(p, "contents/"):
		path := strings.TrimPrefix(p, "contents/")
		br, _ := body["branch"].(string)
		if !strings.HasPrefix(br, BranchPrefix) {
			f.t.Errorf("write aimed at %q", br)
		}
		if f.failPuts > 0 {
			f.failPuts--
			writeJSON(w, 502, map[string]string{"message": "Bad Gateway"})
			return
		}
		if !f.refs[br] {
			writeJSON(w, 404, map[string]string{"message": "Branch not found"})
			return
		}
		if f.files[br] == nil {
			f.files[br] = map[string]bool{}
		}
		f.files[br][path] = true
		if f.blobs[br] == nil {
			f.blobs[br] = map[string]string{}
		}
		raw, _ := base64.StdEncoding.DecodeString(fmt.Sprint(body["content"]))
		f.blobs[br][path] = gitBlobSHA(raw)
		f.commits[br]++
		writeJSON(w, 201, map[string]any{"content": map[string]string{"path": path}})

	case req.Method == http.MethodGet && p == "pulls":
		// GET pulls?head=o:bot/…&state=open — lets a fixed client look before posting.
		head := strings.TrimPrefix(req.URL.Query().Get("head"), "o:")
		state := req.URL.Query().Get("state")
		out := []map[string]any{}
		for _, pr := range f.prs {
			if (head == "" || pr.Head == head) && (state == "" || state == "all" || pr.State == state) {
				out = append(out, map[string]any{"number": pr.Number, "state": pr.State,
					"html_url": prURL(pr.Number), "head": map[string]string{"ref": pr.Head}, "body": pr.Body})
			}
		}
		writeJSON(w, 200, out)

	case req.Method == http.MethodPost && p == "pulls":
		head, _ := body["head"].(string)
		for _, pr := range f.prs {
			if pr.Head == head && pr.State == "open" {
				writeJSON(w, 422, map[string]string{"message": "A pull request already exists for o:" + head})
				return
			}
		}
		prBody, _ := body["body"].(string)
		pr := fakePR{Number: 100 + len(f.prs), Head: head, State: "open", Body: prBody}
		f.prs = append(f.prs, pr)
		if f.dropPRResponses > 0 {
			f.dropPRResponses--
			hj, ok := w.(http.Hijacker)
			if !ok {
				f.t.Fatal("test server cannot hijack")
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close() // PR exists on the server; the client hears nothing
			}
			return
		}
		writeJSON(w, 201, map[string]any{"number": pr.Number, "html_url": prURL(pr.Number)})

	default:
		if req.Method != http.MethodGet {
			f.t.Errorf("unexpected write: %s %s", req.Method, p)
		}
		writeJSON(w, 404, map[string]string{"message": "Not Found"})
	}
}

// gitBlobSHA is git's object id for content — what GitHub's contents API
// returns as "sha". (E: replaces the constant "BLOB" so a client can tell its
// own bytes from someone else's, as it can against real GitHub.)
func gitBlobSHA(b []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(b))
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

func prURL(n int) string { return "https://github.com/o/wiki/pull/" + strconv.Itoa(n) }

// tally is what one request left behind on the fake GitHub.
type tally struct {
	Branches []string
	Commits  int
	PRs      int
}

func (f *fakeGH) tally() tally {
	f.mu.Lock()
	defer f.mu.Unlock()
	var t tally
	for name := range f.refs {
		t.Branches = append(t.Branches, name)
	}
	for _, n := range f.commits {
		t.Commits += n
	}
	t.PRs = len(f.prs)
	return t
}

func (f *fakeGH) logTally(t *testing.T) tally {
	got := f.tally()
	t.Logf("요청 결과: 브랜치 %d %v / 커밋 %d / PR %d", len(got.Branches), got.Branches, got.Commits, got.PRs)
	return got
}

// sameRequest is the proposal one Slack event produces. Redelivery, a second
// worker, or a retry after a crash all arrive here with exactly these values.
func sameRequest() Proposal {
	return Proposal{
		Slug:  "topics/cs/grpc.md",
		Title: "노트: gRPC",
		Body:  "왜 여기인지",
		Files: []File{
			{Path: "topics/cs/grpc.md", Content: "---\ntitle: gRPC\n---\n\n# gRPC\n"},
			{Path: "topics/cs/README.md", Content: "# cs\n- [gRPC](grpc.md)\n"},
		},
	}
}

const wantBranch = "bot/note-topics-cs-grpc"

// ---- 현재 동작 고정 (통과) ----

// TestB_Current_NameCollisionMakesNumberedBranch pins today's behavior: when
// bot/note-<slug> is taken, createBranch silently makes bot/note-<slug>-2 and
// opens a second PR on it. It does not ask whether the taken branch belongs to
// the same request. This is the mechanism every duplicate below goes through.
func TestB_Current_NameCollisionMakesNumberedBranch(t *testing.T) {
	f := newFakeGH(t)
	c := f.client(t)
	ctx := context.Background()

	first, err := c.Propose(ctx, sameRequest())
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.Propose(ctx, sameRequest())
	if err != nil {
		t.Fatal(err)
	}
	got := f.logTally(t)

	if first.Branch != wantBranch || second.Branch != wantBranch+"-2" {
		t.Errorf("branches = %q, %q; want %q, %q", first.Branch, second.Branch, wantBranch, wantBranch+"-2")
	}
	if first.Number == second.Number {
		t.Errorf("expected two different PRs today, got #%d twice", first.Number)
	}
	if len(got.Branches) != 2 || got.Commits != 4 || got.PRs != 2 {
		t.Errorf("tally = %+v; today one request delivered twice leaves 2 branches / 4 commits / 2 PRs", got)
	}

	// The -2 … -5 ladder ends in an error on the sixth delivery.
	for i := 3; i <= 5; i++ {
		if _, err := c.Propose(ctx, sameRequest()); err != nil {
			t.Fatalf("delivery %d: %v", i, err)
		}
	}
	if _, err := c.Propose(ctx, sameRequest()); err == nil {
		t.Error("6th delivery: expected the 'branch name keeps colliding' error")
	}
	f.logTally(t)
}

// ---- 재현 (지금은 실패) ----

// TestB_Repro_RedeliveredEventOpensOnePR — 같은 이벤트 재전달.
//
// Slack 재시도는 게이트웨이가 X-Slack-Retry-Num으로 거르지만, SQS의 at-least-once
// 재전달이나 워커 Lambda 재시도는 Propose까지 같은 요청을 다시 들고 온다.
// 있어야 할 동작: 같은 요청은 브랜치 하나, PR 하나로 끝나고 두 번째 호출은 첫 PR을 돌려준다.
// 지금 동작: bot/note-topics-cs-grpc-2를 새로 만들고 PR을 하나 더 연다.
func TestB_Repro_RedeliveredEventOpensOnePR(t *testing.T) {
	f := newFakeGH(t)
	c := f.client(t)
	ctx := context.Background()

	first, err := c.Propose(ctx, sameRequest())
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.Propose(ctx, sameRequest())
	got := f.logTally(t)

	if err != nil {
		t.Errorf("redelivery returned an error instead of the existing PR: %v", err)
	}
	if got.PRs != 1 || len(got.Branches) != 1 {
		t.Errorf("one request left %d branches %v and %d PRs; want 1 and 1", len(got.Branches), got.Branches, got.PRs)
	}
	if second.Number != first.Number {
		t.Errorf("redelivery answered PR #%d, first delivery #%d; want the same PR", second.Number, first.Number)
	}
}

// TestB_Repro_ConcurrentWorkersOpenOnePR — 동시 실행.
//
// 같은 요청을 두 워커가 동시에 처리한다(SQS 가시성 시간 초과 뒤 재전달 등).
// 둘 다 기준 브랜치 조회를 마친 뒤에 브랜치를 만들도록 가짜 서버가 붙잡아 둔다.
// 있어야 할 동작: PR은 하나다. 둘 중 하나가 지고, 진 쪽은 이긴 쪽의 PR을 가리킨다.
// 지금 동작: 422를 받은 쪽이 -2 브랜치를 만들어 PR이 둘이 된다.
func TestB_Repro_ConcurrentWorkersOpenOnePR(t *testing.T) {
	f := newFakeGH(t)
	f.gate(2)
	c := f.client(t)

	var wg sync.WaitGroup
	results := make([]Result, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = c.Propose(context.Background(), sameRequest())
		}(i)
	}
	wg.Wait()
	got := f.logTally(t)
	t.Logf("worker results: %+v / %+v, errs: %v / %v", results[0], results[1], errs[0], errs[1])

	if got.PRs != 1 {
		t.Errorf("two concurrent workers on one request opened %d PRs; want 1", got.PRs)
	}
	if len(got.Branches) != 1 {
		t.Errorf("two concurrent workers on one request made %d branches %v; want 1", len(got.Branches), got.Branches)
	}
}

// TestB_Repro_RetryAfterAbortReusesBranch — 브랜치 생성 직후 중단.
//
// 첫 실행이 브랜치를 만든 직후 멈춘다(여기서는 첫 파일 쓰기가 502). 브랜치는 남고
// PR은 없다. 같은 요청이 다시 오면,
// 있어야 할 동작: 남은 bot/note-topics-cs-grpc를 이어서 쓰고 PR 하나를 연다.
// 지금 동작: 그 브랜치를 "다른 제안이 열려 있다"로 보고 -2를 만든다. 빈 브랜치가 고아로 남는다.
func TestB_Repro_RetryAfterAbortReusesBranch(t *testing.T) {
	f := newFakeGH(t)
	f.failPuts = 1
	c := f.client(t)
	ctx := context.Background()

	res, err := c.Propose(ctx, sameRequest())
	if err == nil {
		t.Fatal("first run was supposed to stop after the branch was created")
	}
	t.Logf("first run: branch=%q err=%v", res.Branch, err)
	f.logTally(t)

	second, err := c.Propose(ctx, sameRequest())
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	got := f.logTally(t)

	if second.Branch != wantBranch {
		t.Errorf("retry wrote to %q; want it to resume %q", second.Branch, wantBranch)
	}
	if len(got.Branches) != 1 {
		t.Errorf("one request left %d branches %v; want 1 (no orphan)", len(got.Branches), got.Branches)
	}
	if got.PRs != 1 {
		t.Errorf("PRs = %d; want 1", got.PRs)
	}
}

// TestB_Repro_LostPRResponseIsNotRetriedIntoDuplicate — PR 성공 직후 응답 유실.
//
// POST pulls가 서버에서는 성공했는데 응답이 오기 전에 연결이 끊긴다.
// 지금 동작 두 가지를 잡는다.
//  1. 첫 호출이 "PR을 열지 못했어요"라고 확정 실패로 보고한다. 실제로는 PR이 열려
//     있으므로 이건 실패가 아니라 결과 불명이다(G1: 결과를 알 수 없는 쓰기를 성공으로도,
//     실패로도 단정하지 않는다).
//  2. 같은 요청을 다시 보내면 -2 브랜치와 두 번째 PR이 생긴다.
//
// 있어야 할 동작: 결과 불명을 구분할 수 있는 오류를 돌려주고, 재시도는 기존 PR을 찾아
// 그 PR을 돌려준다(AGENTS.md "POST는 결과가 불확실할 때 그대로 재전송하지 않는다").
func TestB_Repro_LostPRResponseIsNotRetriedIntoDuplicate(t *testing.T) {
	f := newFakeGH(t)
	f.dropPRResponses = 1
	c := f.client(t)
	ctx := context.Background()

	_, err := c.Propose(ctx, sameRequest())
	if err == nil {
		t.Fatal("first run: expected the lost response to surface as an error")
	}
	t.Logf("first run err: %v", err)
	after1 := f.logTally(t)
	if after1.PRs != 1 {
		t.Fatalf("fake GitHub should hold the PR even though the answer was lost, has %d", after1.PRs)
	}
	if strings.Contains(err.Error(), "PR을 열지 못했어요") {
		t.Errorf("a lost response is reported as a definite failure (%q) while PR #%d is open; want 'result unknown'",
			err, f.prs[0].Number)
	}

	second, err := c.Propose(ctx, sameRequest())
	got := f.logTally(t)
	if err != nil {
		t.Errorf("retry: %v", err)
	}
	if got.PRs != 1 {
		t.Errorf("one request left %d PRs after a lost response and one retry; want 1", got.PRs)
	}
	if second.Number != after1PRNumber(f) {
		t.Errorf("retry answered PR #%d; want the PR that was already open (#%d)", second.Number, after1PRNumber(f))
	}
}

func after1PRNumber(f *fakeGH) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.prs) == 0 {
		return 0
	}
	return f.prs[0].Number
}

// ---- 이벤트 ID 추적: 접수 → 큐 → 워커 → 쓰기 ----

// slackEnvelope is an Events API payload as Slack sends it. event_id sits on the
// outer envelope, not on the inner event.
const slackEnvelope = `{
  "type": "event_callback",
  "event_id": "Ev0B0REPRO",
  "event_time": 1765760000,
  "event": {
    "type": "app_mention",
    "channel": "C0B",
    "user": "U0B",
    "text": "<@UBOT> 올려줘",
    "ts": "1765760000.000100"
  }
}`

// TestB_Repro_EventIDSurvivesIntake — 1단계 접수.
// slackevents.ParseAppMention이 봉투의 event_id를 어느 필드에도 싣지 않는다.
// 그래서 cmd/bot의 gateway는 jobs.Job.EventID를 채울 값이 없다(채우는 코드도 없다).
func TestB_Repro_EventIDSurvivesIntake(t *testing.T) {
	m, ok := slackevents.ParseAppMention(slackEnvelope)
	if !ok {
		t.Fatal("envelope did not parse as app_mention")
	}
	if !anyStringFieldEquals(m, "Ev0B0REPRO") {
		t.Errorf("slackevents.AppMention dropped event_id: %+v", m)
	}
}

// TestB_Current_JobCanCarryEventID — 2단계 큐. 봉투(jobs.Job)에는 칸이 있다(통과).
// 다만 cmd/bot/main.go gateway가 jobs.Job을 만들 때 EventID를 넣지 않는다.
func TestB_Current_JobCanCarryEventID(t *testing.T) {
	b, err := jobs.Job{Channel: "C0B", EventID: "Ev0B0REPRO"}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	j, err := jobs.Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	if j.EventID != "Ev0B0REPRO" {
		t.Errorf("EventID lost on the queue round trip: %q", j.EventID)
	}
}

// TestB_Repro_ProposalCarriesRequestKey — 4단계 쓰기.
// wikiwrite.Proposal에는 요청을 식별할 칸(이벤트 ID, 요청 ID, 멱등 키)이 없다.
// 3단계 brain.Ask도 Text와 File뿐이다. 그래서 Propose는 "같은 요청의 재시도"와
// "같은 노트에 대한 새 제안"을 구별할 수 없고, 둘 다 -2 브랜치로 간다.
func TestB_Repro_ProposalCarriesRequestKey(t *testing.T) {
	typ := reflect.TypeOf(Proposal{})
	var names []string
	for i := 0; i < typ.NumField(); i++ {
		n := typ.Field(i).Name
		names = append(names, n)
		l := strings.ToLower(n)
		if strings.Contains(l, "eventid") || strings.Contains(l, "requestid") || strings.Contains(l, "idempoten") {
			return
		}
	}
	t.Errorf("wikiwrite.Proposal has no request key field (fields: %v)", names)
}

func anyStringFieldEquals(v any, want string) bool {
	rv := reflect.ValueOf(v)
	for i := 0; i < rv.NumField(); i++ {
		if f := rv.Field(i); f.Kind() == reflect.String && f.String() == want {
			return true
		}
	}
	return false
}
