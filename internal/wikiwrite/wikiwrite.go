// Package wikiwrite opens pull requests against the memories wiki.
//
// It is a separate package from `wiki` on purpose. The read client and the
// write client hold different credentials on different types, so no code path
// that only has a *wiki.Client can reach the write token — the separation is
// enforced by the type system rather than by care.
//
// Three rules are enforced here in code, not in the prompt:
//
//   - every commit lands on a branch whose name starts with "bot/"; the base
//     branch is never written to
//   - every path is checked against wiki.IsWritablePath before it is sent
//   - the merge API is not implemented. The bot opens a PR and stops. Merging
//     is a human's, and closing the PR is a complete undo.
package wikiwrite

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/WoodrowDy/memories-wiki-bot/internal/wiki"
)

// BranchPrefix is the only namespace this bot may create or commit to.
const BranchPrefix = "bot/"

const maxFilesPerProposal = 5

type Config struct {
	Owner string
	Repo  string
	Base  string // base branch, default "main"

	// Token is GITHUB_WRITE_TOKEN — a fine-grained PAT scoped to this one repo
	// with Contents R/W + Pull requests R/W and nothing else. Kept on this type
	// so it is unreachable from the read client.
	Token string

	// Environment is the first part of every write key. Two environments that
	// somehow share a repo must never resume each other's branches. Default
	// "personal".
	Environment string

	// DryRun makes Propose return the plan and stop. No request of any kind —
	// read or write — leaves the process, so a dry-run client needs no token
	// and has no claim store to consult: the plan is built fresh on every call
	// (automation-hub dry-run.md, G0 decision B).
	DryRun bool
}

type Client struct {
	cfg  Config
	api  string // GitHub API root; swapped for a test server in package tests
	http *http.Client
}

func New(cfg Config) *Client {
	if cfg.Base == "" {
		cfg.Base = "main"
	}
	if cfg.Environment == "" {
		cfg.Environment = "personal"
	}
	return &Client{
		cfg:  cfg,
		api:  "https://api.github.com",
		http: &http.Client{Timeout: 12 * time.Second},
	}
}

// Enabled reports whether a write token was configured. When false the bot
// keeps answering questions and simply cannot propose notes. A dry-run client
// is enabled without a token because it never sends anything.
func (c *Client) Enabled() bool { return c != nil && (c.cfg.Token != "" || c.cfg.DryRun) }

// File is one file to write in a proposal.
type File struct {
	Path    string
	Content string
}

// Proposal is one pull request.
type Proposal struct {
	// RequestID names the request this write belongs to: the Slack event_id,
	// carried from the gateway through the queue and brain.Ask. Redelivery,
	// a second worker and a retry after a crash all carry the same value, and
	// that is how they find the branch and PR the first attempt left.
	//
	// Empty means the caller could not identify the request. The key then
	// falls back to environment, action and target alone, so an unidentified
	// request can at worst meet an earlier one for the same note as a
	// duplicate or a conflict — never as a second PR.
	RequestID string

	Slug  string // the target note path; branch becomes "bot/note-<slug>[-<key>]"
	Title string
	Body  string
	Files []File
}

// action is the third part of the write key. This client does exactly one
// kind of write.
const action = "note-proposal"

// Outcome is what happened to the write, in automation-hub's vocabulary
// (execution-record.md tool-call outcome).
type Outcome string

const (
	OutcomeApplied   Outcome = "applied"   // this call made the change
	OutcomeDuplicate Outcome = "duplicate" // an earlier call with the same key and content already made it
	OutcomePlanned   Outcome = "planned"   // dry run: nothing was sent
	OutcomeUnknown   Outcome = "unknown"   // a write may or may not have landed
	OutcomeConflict  Outcome = "conflict"  // the same key already holds different content
	OutcomeFailed    Outcome = "failed"    // definitely not applied
)

// Result is what the caller reports back to Slack.
type Result struct {
	PRURL   string   `json:"pr_url"`
	Number  int      `json:"pr_number"`
	State   string   `json:"pr_state,omitempty"` // open / closed, for a duplicate
	Branch  string   `json:"branch"`
	Files   []string `json:"files"`
	Outcome Outcome  `json:"outcome"`
	Key     string   `json:"key"` // digest of the write key; also in the PR body marker
}

// Plan is everything Propose would do, computed without a single request.
type Plan struct {
	Key         string // 32 lowercase hex: digest of environment, request, action, target
	ContentHash string // 64 lowercase hex: digest of the approved paths and their exact bytes
	Branch      string
	Target      string
	Files       []string
}

// Error codes. These are classification codes for an execution record, never
// sentences: an error's text can carry a GitHub response body.
const (
	CodeOutcomeUnknown = "outcome_unknown"
	CodeConflict       = "conflict"
	CodeFailed         = "tool_failed" // same code as automation-hub: nothing was changed
)

var (
	// ErrOutcomeUnknown: a write was sent and its effect could not be
	// confirmed. Do not resend it; the next delivery of the same request
	// checks GitHub and resumes or reports the existing PR.
	ErrOutcomeUnknown = errors.New(CodeOutcomeUnknown)
	// ErrConflict: the request's key already holds different content.
	ErrConflict = errors.New(CodeConflict)
)

// WriteError is every error Propose returns once input validation has passed.
type WriteError struct {
	Code    string  // CodeOutcomeUnknown, CodeConflict or CodeFailed
	Outcome Outcome // unknown, conflict or failed
	Branch  string  // set once the branch is known to exist
	PR      int     // set when an existing PR is involved
	msg     string
	err     error
}

func (e *WriteError) Error() string {
	if e.err != nil {
		return e.msg + ": " + e.err.Error()
	}
	return e.msg
}

func (e *WriteError) Unwrap() error { return e.err }

func (e *WriteError) Is(target error) bool {
	switch target {
	case ErrOutcomeUnknown:
		return e.Code == CodeOutcomeUnknown
	case ErrConflict:
		return e.Code == CodeConflict
	}
	return false
}

func unknownErr(branch, msg string, err error) error {
	return &WriteError{Code: CodeOutcomeUnknown, Outcome: OutcomeUnknown, Branch: branch,
		msg: "결과 불명 — " + msg + ". 같은 요청을 그대로 다시 보내지 말고 GitHub의 bot/ 브랜치와 PR을 먼저 확인하세요", err: err}
}

func conflictErr(branch string, pr int, msg string) error {
	return &WriteError{Code: CodeConflict, Outcome: OutcomeConflict, Branch: branch, PR: pr,
		msg: "충돌 — " + msg + ". 같은 요청에 다른 내용이 와서 아무것도 쓰지 않았어요"}
}

func failedErr(branch, msg string, err error) error {
	return &WriteError{Code: CodeFailed, Outcome: OutcomeFailed, Branch: branch, msg: msg, err: err}
}

// validate checks everything that can be checked without GitHub.
func (c *Client) validate(p Proposal) error {
	if len(p.Files) == 0 {
		return fmt.Errorf("PR에 담을 파일이 없어요")
	}
	if len(p.Files) > maxFilesPerProposal {
		return fmt.Errorf("한 PR에 파일 %d개는 너무 많아요 (최대 %d개)", len(p.Files), maxFilesPerProposal)
	}
	seen := map[string]bool{}
	for _, f := range p.Files {
		if !wiki.IsWritablePath(f.Path) {
			return fmt.Errorf("쓸 수 없는 경로: %q (topics/ daily/ personal/ projects/ 아래 .md만 가능)", f.Path)
		}
		if seen[f.Path] {
			return fmt.Errorf("같은 경로가 두 번 들어왔어요: %q", f.Path)
		}
		seen[f.Path] = true
		if strings.TrimSpace(f.Content) == "" {
			return fmt.Errorf("%s의 내용이 비었어요", f.Path)
		}
	}
	// The target is part of the key, so it must be something this proposal
	// actually writes; otherwise two different writes could share a key.
	if !seen[p.Slug] {
		return fmt.Errorf("대상 노트 %q가 PR 파일 목록에 없어요", p.Slug)
	}
	if strings.TrimSpace(p.Title) == "" {
		return fmt.Errorf("PR 제목이 비었어요")
	}
	if strings.ContainsAny(p.RequestID, "|\n") {
		return fmt.Errorf("요청 ID 형식이 이상해요")
	}
	return nil
}

// Plan validates p and returns the key, content hash and branch it maps to.
// It makes no request.
func (c *Client) Plan(p Proposal) (Plan, error) {
	if err := c.validate(p); err != nil {
		return Plan{}, err
	}
	key := writeKey(c.cfg.Environment, p.RequestID, action, p.Slug)
	branch := BranchPrefix + "note-" + slugify(p.Slug)
	if p.RequestID != "" {
		// The request goes into the name, so two separate requests for the same
		// note get two branches instead of a numbered ladder, and a redelivered
		// request lands on exactly the branch it left.
		branch += "-" + key[:8]
	}
	pl := Plan{Key: key, ContentHash: contentHash(p.Files), Branch: branch, Target: p.Slug}
	for _, f := range p.Files {
		pl.Files = append(pl.Files, f.Path)
	}
	return pl, nil
}

// Propose makes sure exactly one branch and one PR exist for this request.
//
// The order is: look for a PR the request already opened; create the branch
// (a 422 "already exists" means an earlier attempt made it, so resume); write
// only the files that are not already there; open the PR. Every step reads
// before it writes, so a redelivered, concurrent or resumed request converges
// on the same branch and PR.
//
// Nothing is retried inside one call. A write whose answer is lost or comes
// back 5xx ends the call with ErrOutcomeUnknown; the next delivery is what
// finds out what happened.
func (c *Client) Propose(ctx context.Context, p Proposal) (Result, error) {
	var res Result

	if !c.Enabled() {
		return res, fmt.Errorf("쓰기 토큰(GITHUB_WRITE_TOKEN)이 없어서 PR을 열 수 없어요")
	}
	pl, err := c.Plan(p)
	if err != nil {
		return res, err
	}
	res.Key, res.Branch = pl.Key, pl.Branch
	if c.cfg.DryRun {
		res.Files, res.Outcome = pl.Files, OutcomePlanned
		return res, nil
	}
	marker := prMarker(pl)

	// 1. A PR this key already opened, open or closed, is the answer. A closed
	// one is not reopened or replaced: closing was a human's decision.
	if pr, found, err := c.findPR(ctx, pl.Branch); err != nil {
		return res, failedErr("", "기존 PR을 확인하지 못했어요", err)
	} else if found {
		return c.existing(res, pl, pr)
	}

	// 2. The branch. Created from base, or found from an earlier attempt.
	baseSHA, err := c.refSHA(ctx, c.cfg.Base)
	if err != nil {
		return res, failedErr("", "기준 브랜치를 읽지 못했어요", err)
	}
	resumed, err := c.createBranch(ctx, pl.Branch, baseSHA)
	if err != nil {
		return res, err
	}

	// 3. Files: write only what is not already there.
	for _, f := range p.Files {
		if err := c.syncFile(ctx, pl.Branch, f, resumed); err != nil {
			return res, err
		}
		res.Files = append(res.Files, f.Path)
	}

	// 4. The PR. GitHub allows one open PR per head branch, so a second POST
	// for the same branch cannot open a second PR; it gets 422 and we read
	// the one that is there.
	num, prURL, err := c.openPR(ctx, pl.Branch, p.Title, p.Body+"\n\n"+marker)
	if err != nil {
		if !isPRExists(err) {
			return res, err
		}
		pr, found, ferr := c.findPR(ctx, pl.Branch)
		if ferr != nil || !found {
			return res, unknownErr(pl.Branch, "PR이 이미 있다는 답을 받았지만 그 PR을 읽지 못했어요", ferr)
		}
		return c.existing(res, pl, pr)
	}
	res.Number, res.PRURL, res.Outcome = num, prURL, OutcomeApplied
	return res, nil
}

// existing turns a PR found on this key's branch into a duplicate result, or
// a conflict when the PR holds different content.
func (c *Client) existing(res Result, pl Plan, pr pullRequest) (Result, error) {
	k, h, ok := parseMarker(pr.Body)
	if !ok || k != pl.Key {
		return res, conflictErr(pl.Branch, pr.Number,
			fmt.Sprintf("브랜치 %s의 PR #%d은 이 요청이 연 것인지 확인할 수 없어요", pl.Branch, pr.Number))
	}
	if h != pl.ContentHash {
		return res, conflictErr(pl.Branch, pr.Number,
			fmt.Sprintf("이 요청으로 이미 연 PR #%d의 내용과 지금 내용이 달라요", pr.Number))
	}
	res.Number, res.PRURL, res.State = pr.Number, pr.HTMLURL, pr.State
	res.Files, res.Outcome = pl.Files, OutcomeDuplicate
	return res, nil
}

// ---- GitHub calls ----

func (c *Client) refSHA(ctx context.Context, branch string) (string, error) {
	var out struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	err := c.do(ctx, http.MethodGet,
		fmt.Sprintf("git/ref/heads/%s", url.PathEscape(branch)), nil, &out)
	if err != nil {
		return "", fmt.Errorf("기준 브랜치 %s를 찾지 못했어요: %w", branch, err)
	}
	if out.Object.SHA == "" {
		return "", fmt.Errorf("기준 브랜치 %s의 커밋을 못 읽었어요", branch)
	}
	return out.Object.SHA, nil
}

// createBranch makes branch from baseSHA. It reports resumed=true when the
// branch already exists: the name comes from the request's key, so an
// existing branch is this request's earlier attempt (or a concurrent one),
// never another proposal. No number is appended and no second branch made.
func (c *Client) createBranch(ctx context.Context, branch, baseSHA string) (resumed bool, err error) {
	if !strings.HasPrefix(branch, BranchPrefix) {
		return false, failedErr("", fmt.Sprintf("봇은 %s* 브랜치만 만들 수 있어요 (받은 값: %q)", BranchPrefix, branch), nil)
	}
	body := map[string]string{"ref": "refs/heads/" + branch, "sha": baseSHA}
	err = c.do(ctx, http.MethodPost, "git/refs", body, nil)
	switch {
	case err == nil:
		return false, nil
	case isAlreadyExists(err):
		return true, nil
	case uncertain(err):
		return false, unknownErr("", "브랜치 생성 요청의 결과를 확인하지 못했어요", err)
	default:
		return false, failedErr("", "브랜치를 만들지 못했어요", err)
	}
}

// syncFile makes f's exact bytes the content of f.Path on branch.
//
// A file already holding those bytes is left alone: that is the checkpoint an
// interrupted attempt reached. On a branch this call created, any other
// content is the base's and gets replaced. On a resumed branch, content that
// is neither ours nor the base's was written by something else under this
// key, which is a conflict.
func (c *Client) syncFile(ctx context.Context, branch string, f File, resumed bool) error {
	cur, err := c.fileSHA(ctx, branch, f.Path)
	if err != nil {
		return failedErr(branch, fmt.Sprintf("%s의 현재 상태를 못 읽었어요", f.Path), err)
	}
	if cur == blobSHA(f.Content) {
		return nil
	}
	if cur != "" && resumed {
		base, err := c.fileSHA(ctx, c.cfg.Base, f.Path)
		if err != nil {
			return failedErr(branch, fmt.Sprintf("%s의 기준 상태를 못 읽었어요", f.Path), err)
		}
		if cur != base {
			return conflictErr(branch, 0, fmt.Sprintf("브랜치 %s의 %s에 다른 내용이 이미 있어요", branch, f.Path))
		}
	}
	return c.putFile(ctx, branch, f, cur)
}

// putFile writes f on branch. sha is the blob being replaced, "" to create.
// GitHub refuses the write if the file has moved on since sha was read, so a
// concurrent writer cannot be silently overwritten.
func (c *Client) putFile(ctx context.Context, branch string, f File, sha string) error {
	// Belt and braces: the branch is validated again here, at the last point
	// before bytes leave for GitHub, because this is the call that can write.
	if !strings.HasPrefix(branch, BranchPrefix) {
		return fmt.Errorf("봇은 %s* 브랜치에만 쓸 수 있어요 (받은 값: %q)", BranchPrefix, branch)
	}
	if !wiki.IsWritablePath(f.Path) {
		return fmt.Errorf("쓸 수 없는 경로: %q", f.Path)
	}

	body := map[string]string{
		"message": commitMessage(f.Path),
		"content": base64.StdEncoding.EncodeToString([]byte(f.Content)),
		"branch":  branch,
	}
	if sha != "" {
		body["sha"] = sha
	}

	err := c.do(ctx, http.MethodPut, "contents/"+escapePath(f.Path), body, nil)
	switch {
	case err == nil:
		return nil
	case uncertain(err):
		return unknownErr(branch, fmt.Sprintf("%s 쓰기 요청의 결과를 확인하지 못했어요", f.Path), err)
	case isStale(err):
		// Someone wrote this file between our read and our write: most likely
		// a concurrent delivery of the same request. Whether its bytes are
		// ours is not known until the next attempt reads them.
		return unknownErr(branch, fmt.Sprintf("%s를 동시에 다른 실행이 쓰고 있어요", f.Path), err)
	default:
		return failedErr(branch, fmt.Sprintf("%s를 쓰지 못했어요", f.Path), err)
	}
}

// fileSHA returns the blob sha of path on ref, or "" if the file does not exist.
func (c *Client) fileSHA(ctx context.Context, ref, path string) (string, error) {
	var out struct {
		SHA string `json:"sha"`
	}
	err := c.do(ctx, http.MethodGet,
		fmt.Sprintf("contents/%s?ref=%s", escapePath(path), url.QueryEscape(ref)), nil, &out)
	if err != nil {
		if isNotFound(err) {
			return "", nil
		}
		return "", err
	}
	return out.SHA, nil
}

type pullRequest struct {
	Number  int    `json:"number"`
	State   string `json:"state"`
	HTMLURL string `json:"html_url"`
	Body    string `json:"body"`
	Head    struct {
		Ref string `json:"ref"`
	} `json:"head"`
}

// findPR returns the most recent PR, open or closed, whose head is branch.
func (c *Client) findPR(ctx context.Context, branch string) (pullRequest, bool, error) {
	var out []pullRequest
	q := url.Values{}
	q.Set("head", c.cfg.Owner+":"+branch)
	q.Set("state", "all")
	q.Set("per_page", "100")
	if err := c.do(ctx, http.MethodGet, "pulls?"+q.Encode(), nil, &out); err != nil {
		return pullRequest{}, false, err
	}
	var best pullRequest
	found := false
	for _, pr := range out {
		if pr.Head.Ref != "" && pr.Head.Ref != branch {
			continue
		}
		// An open PR wins over a closed one; among equals the newest.
		if !found || (pr.State == "open" && best.State != "open") ||
			(pr.State == best.State && pr.Number > best.Number) {
			best, found = pr, true
		}
	}
	return best, found, nil
}

func (c *Client) openPR(ctx context.Context, branch, title, body string) (int, string, error) {
	var out struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
	}
	req := map[string]any{
		"title": title,
		"body":  body,
		"head":  branch,
		"base":  c.cfg.Base,
	}
	err := c.do(ctx, http.MethodPost, "pulls", req, &out)
	switch {
	case err == nil:
		if out.Number == 0 {
			return 0, "", unknownErr(branch, "PR 생성 응답을 읽지 못했어요", nil)
		}
		return out.Number, out.HTMLURL, nil
	case isPRExists(err):
		return 0, "", err
	case uncertain(err):
		return 0, "", unknownErr(branch, "PR 생성 요청의 결과를 확인하지 못했어요", err)
	default:
		return 0, "", failedErr(branch, fmt.Sprintf("PR을 열지 못했어요 (브랜치 %s는 남아 있어요. 같은 요청이 다시 오면 이어서 씁니다)", branch), err)
	}
}

// ---- keys, hashes, marker ----

// writeKey is the request's identity: environment, original request, action,
// target. It does not include the content — the content is what a key is
// checked against.
func writeKey(env, requestID, act, target string) string {
	sum := sha256.Sum256([]byte("v1|" + env + "|" + requestID + "|" + act + "|" + target))
	return hex.EncodeToString(sum[:16])
}

// contentHash covers the approved paths and their exact bytes, in the order
// given (the first file is the target).
func contentHash(files []File) string {
	h := sha256.New()
	for _, f := range files {
		fmt.Fprintf(h, "%d:%s%d:%s", len(f.Path), f.Path, len(f.Content), f.Content)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// blobSHA is git's object id for content, which is what the contents API
// reports as a file's sha.
func blobSHA(content string) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(content))
	_, _ = io.WriteString(h, content)
	return hex.EncodeToString(h.Sum(nil))
}

const markerPrefix = "<!-- memories-bot-write "

// prMarker is appended to the PR body so a later delivery can tell its own PR
// from any other and compare content without rereading every file.
func prMarker(pl Plan) string {
	return markerPrefix + "key=" + pl.Key + " content=" + pl.ContentHash + " -->"
}

func parseMarker(body string) (key, content string, ok bool) {
	i := strings.LastIndex(body, markerPrefix)
	if i < 0 {
		return "", "", false
	}
	rest := body[i+len(markerPrefix):]
	end := strings.Index(rest, "-->")
	if end < 0 {
		return "", "", false
	}
	for _, kv := range strings.Fields(rest[:end]) {
		switch {
		case strings.HasPrefix(kv, "key="):
			key = strings.TrimPrefix(kv, "key=")
		case strings.HasPrefix(kv, "content="):
			content = strings.TrimPrefix(kv, "content=")
		}
	}
	return key, content, key != "" && content != ""
}

// ---- transport ----

// apiError carries the status code so callers can tell 404 and 422 apart from
// real failures without string matching.
type apiError struct {
	Status int
	Body   string
	Path   string
}

func (e *apiError) Error() string {
	msg := strings.TrimSpace(e.Body)
	if len(msg) > 300 {
		msg = msg[:300]
	}
	return fmt.Sprintf("GitHub %s -> %d: %s", e.Path, e.Status, msg)
}

func isNotFound(err error) bool {
	var e *apiError
	return asAPIError(err, &e) && e.Status == http.StatusNotFound
}

// isPRExists is GitHub's answer to a second PR on the same head branch.
func isPRExists(err error) bool {
	var e *apiError
	return asAPIError(err, &e) && e.Status == http.StatusUnprocessableEntity &&
		strings.Contains(e.Body, "pull request already exists")
}

// isStale is GitHub refusing a contents write because the sha it was given is
// no longer the file's current blob (or the file appeared since it was read).
func isStale(err error) bool {
	var e *apiError
	return asAPIError(err, &e) && (e.Status == http.StatusConflict ||
		(e.Status == http.StatusUnprocessableEntity && strings.Contains(e.Body, "sha")))
}

// uncertain reports whether a write that ended in err may still have been
// applied: no response at all (connection cut, timeout, unreadable body) or a
// 5xx, which GitHub can return after the change is already made. A 4xx is a
// definite refusal.
func uncertain(err error) bool {
	var e *apiError
	if asAPIError(err, &e) {
		return e.Status >= 500
	}
	return true
}

func isAlreadyExists(err error) bool {
	var e *apiError
	return asAPIError(err, &e) && e.Status == http.StatusUnprocessableEntity &&
		strings.Contains(e.Body, "already exists")
}

func asAPIError(err error, out **apiError) bool {
	for err != nil {
		if e, ok := err.(*apiError); ok {
			*out = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var rdr io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}

	endpoint := fmt.Sprintf("%s/repos/%s/%s/%s", c.api, c.cfg.Owner, c.cfg.Repo, path)
	req, err := http.NewRequestWithContext(ctx, method, endpoint, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "memories-wiki-bot")
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	if rdr != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return &apiError{Status: res.StatusCode, Body: string(body), Path: path}
	}
	if out != nil && len(body) > 0 {
		return json.Unmarshal(body, out)
	}
	return nil
}

// ---- naming ----

func commitMessage(path string) string {
	return fmt.Sprintf("bot: %s 정리", path)
}

// escapePath percent-escapes each path segment. Note names can be Korean, and
// an unescaped segment would break the contents API.
func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

// slugify turns a note path into a branch-safe name.
//
// A Korean note name leaves nothing behind after ASCII filtering, which would
// collapse topics/cs/동시성.md and topics/cs/병렬성.md onto the same "topics-cs"
// branch. Whenever the note's own filename contributes nothing, a short stable
// hash of the full path is appended: different notes get different branches,
// and the same note retried gets the same branch.
func slugify(s string) string {
	s = strings.TrimSuffix(s, ".md")

	out := asciiSlug(s)
	if len(out) > 60 {
		out = strings.Trim(out[:60], "-")
	}

	name := s
	if i := strings.LastIndex(s, "/"); i >= 0 {
		name = s[i+1:]
	}
	if asciiSlug(name) == "" {
		h := fnv.New32a()
		_, _ = h.Write([]byte(s))
		suffix := fmt.Sprintf("%08x", h.Sum32())
		if out == "" {
			return suffix
		}
		return out + "-" + suffix
	}
	return out
}

// asciiSlug lowercases and keeps [a-z0-9], collapsing everything else to a
// single dash.
func asciiSlug(s string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}
