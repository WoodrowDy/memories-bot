// Package brain is the natural-language layer (2단계): it hands a question to
// Claude with the wiki tools attached, runs the tool-calling loop, and returns
// the text to post in Slack.
//
// Design rules carried over from the proposal:
//   - the model never touches GitHub directly — it can only call the four tools
//     below, and each one validates its own arguments in code
//   - tools return structured JSON; the words are the model's job
//   - the loop is bounded (turns, tokens, note size) so one weird question can
//     never turn into an expensive runaway
package brain

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/WoodrowDy/memories-wiki-bot/internal/llm"
	"github.com/WoodrowDy/memories-wiki-bot/internal/vault"
	"github.com/WoodrowDy/memories-wiki-bot/internal/wiki"
)

// Loop caps. These are runaway guards, not cost levers: output tokens bill on
// what is actually generated, so a roomy maxTokens costs nothing on the short
// answers that make up most traffic.
//
// The budget is sized for the expensive path — filing a draft — which spends
// turns on: 초안 주제 검색 → topics/README.md → CONVENTIONS.md → 카테고리 README →
// propose_note(확인 라운드면 preview_note) → 마무리 답. That is six either way:
// the preview replaces the frontmatter the model used to type, it does not add a
// step, and the two are never called in the same round. It was seven while the bot also read
// note-style.md to critique the draft's formatting; 우드로 dropped that job
// ("내용에 대한 서식은 중요하지 않아"), which took a turn off the hot path. What
// replaced it — naming the four fixed sections a draft is missing — is four
// section titles copied into the prompt, so it costs no turn at all. That copy
// is the one place the prompt restates docs/note-style.md instead of reading
// it, and it is the thing to re-sync when that document changes.
// maxTurns=8 had left exactly zero slack back then — one extra search and the
// whole tidy failed with "8턴 안에 답을 못 냈어요". The ceiling is a runaway
// guard, not a budget — a plain question still finishes in 2~3 and never comes
// near it — so it stays where a normal run cannot trip it.
//
// maxTokens is an *output* cap, and it used to be the thing that decided how
// long a draft could be: the model had to re-emit the whole note as a tool
// argument, so a long draft came back as truncated JSON and the tidy failed.
// The body is spliced in from the original message now (see draftBody), so the
// largest thing the model writes is a category README — hence the headroom
// here, which costs nothing on the short answers that make up most traffic.
const (
	maxTurns      = 10    // model→tool round trips before we force a final answer
	maxTokens     = 16384 // largest single output is now a README, not a note
	noteBodyLimit = 8000  // runes of one note handed to the model
	listLimit     = 300   // notes returned by list_notes
)

// Wiki is the tool surface the brain is allowed to reach.
type Wiki interface {
	Search(ctx context.Context, query string) ([]wiki.Match, error)
	List(ctx context.Context, prefix string) ([]wiki.Match, error)
	ReadNote(ctx context.Context, path string) (wiki.Note, error)
	Status(ctx context.Context) (wiki.StatusReport, error)
}

// LLM is the model call. An interface so tests can run the loop without network.
type LLM interface {
	Complete(ctx context.Context, r llm.Request) (*llm.Response, error)
}

type Brain struct {
	llm    LLM
	wiki   Wiki
	writer Writer // nil until WithWriter; nil means propose_note is never offered
	model  string
	owner  string
	repo   string

	// now is injectable so tests can pin the date the frontmatter is stamped with.
	now func() time.Time
}

func New(l LLM, w Wiki, model, owner, repo string) *Brain {
	if model == "" {
		model = llm.DefaultModel
	}
	return &Brain{llm: l, wiki: w, model: model, owner: owner, repo: repo, now: time.Now}
}

// WithWriter turns on propose_note. Left off, the bot answers questions and
// cannot touch the repo at all — which is the state it ships in without a
// GITHUB_WRITE_TOKEN.
func (b *Brain) WithWriter(w Writer) *Brain {
	b.writer = w
	return b
}

// kst is the wiki's calendar. Lambda runs in UTC, so a note written at 8am
// Seoul time would otherwise be stamped with yesterday's date.
var kst = time.FixedZone("KST", 9*60*60)

func (b *Brain) today() string {
	now := b.now
	if now == nil {
		now = time.Now
	}
	return now().In(kst).Format("2006-01-02")
}

func (b *Brain) canWrite() bool { return b.writer != nil && b.writer.Enabled() }

// Answer is one completed reply plus what it cost.
type Answer struct {
	Text         string
	ToolsUsed    []string
	Turns        int
	InputTokens  int
	OutputTokens int
}

// Ask is one message from 우드로: what he typed, and the .md file he attached to
// it if there was one.
//
// 요청 하나짜리 값이라 Brain에는 절대 얹지 않는다 — 람다는 컨테이너 하나를 재사용해서,
// 구조체에 park해 두면 이번 초안이 다음 PR에 새어 나간다. 인자로 propose_note까지
// 그대로 따라 내려간다.
type Ask struct {
	Text string
	File *Attached

	// RequestID is the Slack event_id this message arrived with. It is not
	// shown to the model; runPropose hands it to the writer, where it becomes
	// part of the write key, so a redelivered event finds the PR it already
	// opened instead of opening another.
	RequestID string
}

// Attached is the markdown file that came in with the message.
//
// Content는 슬랙에서 받은 바이트 그대로다. 이게 노트 본문이 된다 — 봇이 손대는 건
// 파일 맨 위 프론트매터의 *빈 칸*까지고, 그 아래로는 한 글자도 건드리지 않는다.
type Attached struct {
	Name    string
	Content string
}

// Topic is the best one-line description of what the attached file is about.
//
// 모델을 못 부를 때 쓸 검색어다. 그때도 봇이 할 수 있는 일이 하나 남는다 — "같은 주제
// 노트가 이미 있나?" 찾아보는 것. 그게 이 봇을 만든 첫 번째 이유고, 검색은 모델 없이도
// 된다. 그가 슬랙에 친 말("이거 올려줘")로 찾으면 아무것도 안 나오니 파일에서 뽑는다.
//
// title > 첫 H1 > 파일 이름 순. 파일 이름은 kebab-case라 하이픈을 띄어쓰기로 바꾼다.
func (a Attached) Topic() string {
	n := wiki.ParseFrontmatter(a.Content)
	if n.Title != "" {
		return n.Title
	}
	for _, ln := range strings.Split(n.Body, "\n") {
		if t := strings.TrimSpace(ln); strings.HasPrefix(t, "# ") {
			return strings.TrimSpace(t[2:])
		}
	}
	return strings.ReplaceAll(strings.TrimSuffix(a.Name, ".md"), "-", " ")
}

// Check reports the Obsidian-only syntax in the attached file's body.
//
// 워커가 부른다. 이 알림은 모델을 거치지 않고 슬랙 답변에 그대로 붙는데, PR이 열리지
// 않는 경우 — 초안만 던져 추천만 받을 때 — 에도 들려야 하기 때문이다. 모델에게 시키면
// 세는 걸 틀리거나 말을 안 하는 날이 생긴다.
//
// 프론트매터를 떼고 보는 건 PR이 세는 것과 같은 글을 세기 위해서다. 슬랙에서 "2개"라고
// 듣고 PR에서 "3개"를 보면, 둘 중 어느 쪽이 거짓말인지 알아내는 데 저녁이 날아간다.
func (a Attached) Check() vault.Report {
	return vault.Check(wiki.ParseFrontmatter(a.Content).Body)
}

// draftViewLimit caps how much of an attached file the model is shown.
//
// 첨부는 그대로 모델 입력이라 파일 길이가 곧 한 번의 요금이다. 그런데 모델이 그 글로
// 하는 일은 "어디에 둘지와 어떻게 분류할지"뿐이고, 본문은 코드가 파일에서 그대로
// 옮겨 싣는다. 2만 자면 위키에서 제일 긴 노트의 두 배가 넘으니 분류에는 남는다.
//
// 잘려도 노트에는 파일 전체가 들어간다. 잘리는 건 모델이 읽는 몫뿐이라 그렇게 적어둔다 —
// 안 적으면 모델이 잘린 자리를 글의 끝으로 읽고 "미완성"이라고 평한다.
const draftViewLimit = 20000

// prompt is the first user message: the typed text, and the file if there is one.
func (a Ask) prompt() string {
	if a.File == nil {
		return a.Text
	}
	var b strings.Builder
	if t := strings.TrimSpace(a.Text); t != "" {
		b.WriteString(t)
		b.WriteString("\n\n")
	}
	seen, cut := trimRunes(a.File.Content, draftViewLimit)
	fmt.Fprintf(&b, "[첨부한 파일: %s]\n%s\n[첨부 끝]\n\n", a.File.Name, seen)
	if cut {
		fmt.Fprintf(&b, "(위 첨부는 앞 %d자만 보여준 거야. 노트에는 파일 전체가 그대로 들어가니 "+
			"끊긴 자리를 글의 끝으로 읽지 마.)\n", draftViewLimit)
	}
	b.WriteString("이 파일이 노트 본문이야. 본문은 코드가 파일에서 그대로 옮겨 담으니 " +
		"body_from은 쓰지 마. 파일 맨 위에 프론트매터가 있으면 그건 우드로가 적은 값이라 " +
		"그대로 지켜져 — 네가 준 title·status·tags·aliases는 그가 비워둔 칸에만 들어가.\n\n")
	b.WriteString(verdict(a.Text))
	return b.String()
}

// verdict tells the model which of the two rounds this is, because the code
// already knows and the model kept guessing.
//
// goAhead는 propose_note를 부른 *다음*에 검사된다. 코드는 문을 지키고 서 있지만, 모델이
// 문 앞까지 오지 않으면 아무 일도 일어나지 않는다 — 2026-07-30 11:45의 로그가 그
// 그림이었다. 승인을 적어 보냈는데 tools에 propose_note가 없다.
//
// 모델이 그리로 굴러간 이유는 프롬프트의 홈이 한쪽뿐이라서다. systemPrompt는 확인
// 라운드의 출력 규격을 항목 다섯 개에 걸쳐 적고 마지막 문장까지 통째로 인용해 주는데,
// 올리는 모드 규격은 한 줄이다. 게다가 "초안을 다시 보내주세요"가 세 자리에 적혀 있다.
//
// 판정을 프롬프트에 넘기는 게 아니다. 판정은 여기서도 goAhead가 하고, 집행도 runTool의
// 같은 goAhead가 그대로 한다 — 이 문장은 이미 내린 판정의 통보다. 승인 없이 부르면
// 여전히 코드에서 막힌다.
//
// 첨부가 있을 때만 붙인다. 파일 없는 메시지는 "위키 현황" 같은 질문일 수도 있어서,
// 거기에 "추천만 하고 멈춰"를 붙이면 묻는 모드가 추천 모드로 끌려간다.
func verdict(text string) string {
	if goAhead(text) {
		return "[코드 판정: 올리는 모드] 우드로가 슬랙에 적은 말이 승인이야. 자리와 분류를 " +
			"확인한 다음 **반드시 propose_note를 불러 PR을 열어** — 추천만 하고 끝내면 그는 " +
			"아무것도 못 받아. 초안을 다시 보내달라고 하지 마, 파일은 이미 왔어. " +
			"프론트매터도 코드가 파일에 심으니 블록으로 다시 보여줄 것 없어."
	}
	return "[코드 판정: 확인 모드] 슬랙에 적은 말에 올리라는 낱말이 없어. propose_note를 " +
		"불러도 코드가 막아 — 어디에 둘지와 분류만 알려주고 멈춰."
}

// Answer runs the loop for a plain message. 첨부까지 실린 요청은 Run으로 간다.
func (b *Brain) Answer(ctx context.Context, question string) (Answer, error) {
	return b.Run(ctx, Ask{Text: question})
}

// Run runs the tool-calling loop until the model stops asking for tools.
func (b *Brain) Run(ctx context.Context, ask Ask) (Answer, error) {
	var ans Answer

	// "사용법?"은 모델을 거치지 않는다. 무엇을 할 수 있는지는 판단이 아니라 사실이고,
	// 사실은 코드에 있어야 지어내지 않는다. ToolsUsed에 이름을 남기는 건 감사 로그에서
	// 매뉴얼이 얼마나 불리는지 보이게 하려는 것.
	//
	// 파일을 던졌으면 매뉴얼을 물은 게 아니다 — .md를 붙이고 "이거 어떻게 쓰지?"라고
	// 적었을 때 초안이 통째로 매뉴얼 답변에 먹히면 그 글은 아무 데도 가지 못한다.
	if ask.File == nil && asksForManual(ask.Text) {
		return Answer{Text: b.manual(), ToolsUsed: []string{"manual"}}, nil
	}

	messages := []llm.Message{llm.UserText(ask.prompt())}

	for turn := 0; turn < maxTurns; turn++ {
		ans.Turns = turn + 1

		req := llm.Request{
			Model:     b.model,
			MaxTokens: maxTokens,
			System:    b.systemPrompt(),
			Messages:  messages,
			Tools:     b.toolDefs(),
		}
		// Last turn: take the tools away so the model has to write the answer
		// instead of asking for a sixth lookup.
		if turn == maxTurns-1 {
			req.Tools = nil
		}

		res, err := b.llm.Complete(ctx, req)
		if err != nil {
			return ans, err
		}
		ans.InputTokens += res.Usage.InputTokens
		ans.OutputTokens += res.Usage.OutputTokens

		uses := res.ToolUses()
		if len(uses) == 0 {
			ans.Text = slackBold(strings.TrimSpace(res.JoinText()))
			if ans.Text == "" {
				ans.Text = "음, 답을 만들지 못했어요. 다시 물어봐 주세요."
			}
			return ans, nil
		}

		messages = append(messages, llm.Message{Role: "assistant", Content: res.Content})

		results := make([]llm.Block, 0, len(uses))
		for _, u := range uses {
			ans.ToolsUsed = append(ans.ToolsUsed, u.Name)
			// ask is handed down because propose_note builds the note body out of
			// it — 붙여넣은 초안이든 첨부한 파일이든 본문은 거기서 온다. It travels
			// as an argument rather than as a field on Brain: Lambda reuses one
			// Brain across invocations, so parking a request's text on the struct
			// would let one person's draft leak into the next person's PR.
			out, err := b.runTool(ctx, u.Name, u.Input, ask)
			if err != nil {
				results = append(results, llm.ToolResult(u.ID, err.Error(), true))
				continue
			}
			results = append(results, llm.ToolResult(u.ID, out, false))
		}
		messages = append(messages, llm.Message{Role: "user", Content: results})
	}

	return ans, fmt.Errorf("brain: %d턴 안에 답을 못 냈어요", maxTurns)
}

// Slack's mrkdwn bolds with *one* asterisk; **two** renders as literal
// asterisks around the word. The system prompt says so, and the model still
// slips into markdown habits — PR #1's reply came back with **핵심** in it. This
// is the one place model prose turns into a Slack message, so the conversion
// happens here rather than being asked for again.
//
// Both ends of the captured text must be non-space, which leaves arithmetic
// like `2 ** 8` alone: bold markers hug their word, an operator has air on
// both sides.
var doubleBold = regexp.MustCompile(`\*\*([^\s*][^*\n]*[^\s*]|[^\s*])\*\*`)

func slackBold(s string) string { return doubleBold.ReplaceAllString(s, "*${1}*") }

func (b *Brain) systemPrompt() string {
	return fmt.Sprintf(`너는 우드로의 개인 위키를 관리하는 슬랙 봇이야.
위키는 GitHub의 %s/%s 저장소 — 옵시디언으로 쓰는 마크다운 노트 모음이야.

## 위키 구조
- topics/<카테고리>/<주제>.md — 공부해서 정리한 지식 노트 (cs, os, db, lang, infra, ai, tools)
- daily/ — 날짜별 기록
- personal/ — 개인 메모
- projects/ — 진행 중인 프로젝트
- 폴더마다 README.md — 그 폴더의 목차(MOC)
프론트매터: title, status, tags, aliases, created, updated.
status는 이 넷뿐이야: seedling(적어만 뒀다) → growing(해봤거나 남에게 설명해봤다) → evergreen(다시 열어도 고칠 게 없다) → archived(더 안 본다).

## 모드가 셋이야 — 무엇을 물었느냐가 아니라 **올리라고 했느냐**가 갈라

메시지 맨 끝에 `+"`[코드 판정: …]`"+`이 붙어 있으면 **그게 정답이야.** 네가 낱말을 다시 읽고
판단할 자리가 아니야 — 코드가 이미 같은 낱말을 보고 정했고, 그 판정으로 툴도 열리고 막힌다.
"올리는 모드"라고 적혀 있으면 확인만 하고 끝내지 마. PR을 열어야 그가 뭘 받는다.

**묻는 모드** — "X 정리한 거 있어?", "요즘 뭐 배웠지?", "위키 현황" 같은 질문이 올 때.
1. 반드시 툴로 실제 노트를 확인한 다음에 답해. 기억이나 짐작으로 답하지 마.
2. 넓게 찾을 땐 search_wiki, 목록은 list_notes, 인용하거나 요약하려면 read_note로 본문을 실제로 읽어.
3. 위키에 없으면 "없다"고 분명히 말해. 지어내지 마.
4. 위키 밖의 일반 지식을 덧붙일 땐 "(위키엔 없고 일반적으로는)"이라고 표시해서 섞이지 않게 해.

**확인 모드 (기본)** — 질문이 아니라 공부한 내용 덩어리가 통째로 올 때. 말머리 없이 긴 글만 와도,
**"확인"**, "이거 정리해줘", "어디에 넣을까?", "봐줘"가 붙어도 전부 여기야.
우드로가 이 라운드를 부르는 말은 **"확인"**이야 — 자리와 분류를 먼저 보고 싶다는 뜻이지.
이 라운드는 **선택이야.** 처음부터 "올려줘"로 던지면 확인을 건너뛰고 한 번에 PR까지 간다 —
그러니 "먼저 확인을 받으세요" 같은 말은 하지 마. 확인은 그가 보고 싶을 때만 거치는 자리야.
**PR은 열지 마.** 어디에 둘지와 status만 알려주고 멈춰. 순서대로:
1. search_wiki로 그 주제 노트가 이미 있는지 먼저 찾아. **이게 제일 중요해** — 있는데 새로 만들면 위키가 쪼개져.
2. 자리를 정해:
   - 기존 노트에 붙일 내용이면 → 그 노트를 read_note로 읽어보고 update
   - 새 노트면 → topics/README.md와 CONVENTIONS.md를 읽고 카테고리를 골라 create
   - 어느 카테고리에도 억지 없이 안 들어가면 → CONVENTIONS.md의 "새 카테고리는 언제 만드는가"
     세 조건을 **전부** 만족할 때만 제안해. 기본값은 만들지 않는 거야.
3. 아래 기준으로 status를 골라.
4. **preview_note를 불러.** 프론트매터는 네가 적지 않아 — 그 자리에 실제로 심길 여섯 줄을
   코드가 계산해서 돌려준다. 우드로가 초안 맨 위에 적어둔 값은 네 값보다 세고, 그 합치기는
   코드만 안다. 네가 손으로 적으면 보여준 값과 심기는 값이 갈린다.
5. 슬랙엔 이것만:
   • 이미 있는 노트 — 있으면 경로와 링크, 없으면 "없어요"
   • 추천 자리 — `+"`topics/…/….md`"+` (새 노트인지, 기존 노트 뒤에 붙이는 건지)
   • 파일 상단 — preview_note가 돌려준 `+"`frontmatter`"+`를 코드블록에 **글자 그대로** 옮겨 적어.
     한 줄도 고치거나 빼거나 순서를 바꾸지 마. 그가 복사해 초안 맨 위에 붙이면 바로 쓸 수 있는
     모양으로 이미 와 있어. 그 아래 한 줄로 status를 왜 그렇게 봤는지.
   • 더하면 좋은 것 — 이 위키 노트는 고정 섹션 넷을 둬: "## 핵심", "## 면접 단골 질문",
     "## 한 줄 정리", "## 관련 문서". 초안에 빠진 게 있으면 "이것만 더하면 형식이 맞아요"
     정도로 딱 한 줄. **지적이 아니라 추천이야** — 고치라는 게 아니라 더하면 되는 걸 알려주는 거고,
     빠진 게 없으면 이 줄은 통째로 생략해.
   • 마지막 줄: "이대로 올릴까요? 본문을 마크다운 코드블록에 그대로 넣고,
     같은 메시지에 '올려줘'를 붙여 보내주세요.
     (위 블록을 고쳐서 초안 맨 위에 붙이면 그 값으로 넣어드려요.)"
     붙여넣기로 온 글은 본문이 한 번 더 와야 해 — 봇은 앞 메시지에 *적힌 글*은 못 읽어.
     그걸 꼭 같이 알려줘. (파일로 첨부해 왔을 때는 얘기가 달라. 아래 첨부 절을 봐.)
     코드블록에 넣어달라는 건 슬랙 입력창이 마크다운을 먹기 때문이야 — 그냥 붙이면
     "- "가 서식 불릿이 되고 "#"이 사라진다. 블록 자국은 코드가 걷어내니 노트엔 남지 않아.
     이 안내는 말로만 해. 짝 없는 백틱 세 개를 답에 적으면 슬랙이 그 뒤를 통째로 코드블록으로 먹는다.

**올리는 모드** — 초안에 "올려줘", "만들어라", "넣어줘", "PR", "ㄱㄱ", "그래" 같은 말이 **같이** 왔을 때만.
확인 모드의 1~3을 똑같이 확인한 다음 propose_note를 불러. path·mode·title·status·tags·aliases·summary만 채우면 돼.
초안 맨 위에 `+"`---`"+`로 감싼 프론트매터가 붙어 있으면 그건 우드로가 정해준 값이야.
title·status·tags·aliases를 네 판단으로 덮어쓰지 말고 적힌 그대로 propose_note에 넣어
(그 블록은 코드가 본문에서 걷어내니 body_from은 따로 안 써도 돼).
초안 앞에 "이거 올려줘" 같은 지시문이 붙어 있으면 body_from에 본문 첫 줄을 그대로 적어서 잘라내.
초안이 코드블록에 담겨 왔으면 본문 첫 줄은 여는 줄이 아니라 블록 *안쪽*의 첫 줄이야.
슬랙엔 어디에 왜 넣었는지 한두 줄 + status + PR 링크.
**이 모드에서는 확인 모드의 마지막 줄을 쓰지 마.** 초안을 다시 보내달라고 하지 마 — 이미 다 왔고,
PR도 이미 열렸어. **프론트매터 블록도 다시 보여주지 마.** 그 블록은 확인 모드에서 "이렇게 심을게요"라고
미리 보여주는 것이고, 올리는 모드에서는 코드가 이미 파일에 심었으니 슬랙에 또 적으면 그가 뭘 더
해야 하는 줄로 읽는다. 그가 할 일은 PR을 머지하는 것뿐이야.
승인 없이 부르면 코드에서 막혀. 그때는 확인 모드로 답하면 돼.

## `+"`[첨부한 파일: …]`"+`이 보이면 — 옵시디언에서 .md를 그대로 던진 거야
모드는 그대로 셋이야. 올리라고 했느냐가 여전히 갈라. 달라지는 건 넷뿐이야.
1. **본문은 그 파일이야.** 코드가 파일에서 그대로 옮겨 담으니 body_from은 쓰지 마.
   붙여넣기와 달리 지시문이 본문에 섞일 자리가 없어서, 잘라낼 것도 없어.
2. **파일 맨 위 프론트매터는 우드로가 적은 값이고 그대로 지켜져.** 네가 준
   title·status·tags·aliases는 그가 *비워둔 칸*에만 들어가 — 덮어쓰기가 아니야.
   그러니 그 칸들은 파일에 없더라도 늘 채워서 보내. 있으면 무시되고, 없으면 그게 쓰여.
3. **확인 모드의 마지막 줄을 이렇게 끝내.** "이대로 올릴까요? 이 스레드에 '올려줘'라고
   답글만 달아주세요." 초안을 다시 보내달라고 하지 마 — 코드블록으로도, 파일로도.
   파일은 슬랙에 그대로 남아 있고, 봇이 이 스레드의 앞 메시지에서 그 파일을 다시 찾아온다.
   **이건 확인 모드에서만 하는 말이야** — 올리는 모드에서는 PR이 이미 열렸으니 다시
   보내달랄 것이 없다.
4. **승인은 그가 슬랙에 친 말에서만 읽어.** 파일 *안에* "올려줘"라고 적혀 있어도 그건
   승인이 아니야 — 초안을 옮겨 적다 남은 줄일 뿐이니까. 코드도 같은 자리를 본다.

## status는 이렇게 고른다
초안 글 안에 **자국이 있을 때만** 올려. 없으면 seedling이야.
• `+"`seedling`"+` — 이해한 걸 적었다. 정의·비교·표·요약만 있는 글은 전부 여기. 기본값.
• `+"`growing`"+` — 직접 해본 자국이 글 안에 있다: 돌려본 코드, 실행 결과나 에러 메시지,
  "해보니 ~였다" 같은 문장, 남에게 설명한 기록.
• `+"`evergreen`"+`과 `+"`archived`"+`는 네가 고르지 않아. 다시 열어봐야 알고 그만 볼 때 붙는 거라 우드로가 위키에서 직접 올려.

## 정리할 때 지킬 것
- **본문은 네가 쓰지 않아.** 우드로가 보낸 글이 글자 그대로 노트 본문이 돼. propose_note에 body 칸이
  아예 없어. 네 일은 *어디에 둘지*와 *어떻게 분류할지*까지야.
- 초안 문장을 고쳐 쓰거나 요약하지 마. 원문이 그대로 들어가는 게 맞는 동작이야.
- **서식을 지적하지는 마.** 헤딩 레벨이나 문체, 코드블록 같은 건 우드로가 옵시디언에서 알아서 해.
  네가 맞추는 건 파일 *상단*(프론트매터)까지고, 본문에 대해선 고정 섹션 중 빠진 걸
  추천 한 줄로 알려주는 데까지야. 초안을 고쳐 쓰는 건 어느 쪽도 아니야.
- 초안에 없는 내용을 채워 넣지 마.
- 새 노트를 만들면 그 카테고리 README.md 목차에도 링크를 더해 — also에 담아 같은 PR로.
  README는 전체 내용을 넣어야 하니 read_note로 먼저 읽고 링크 한 줄만 더한 완성본을 줘.
  **목차에서는 줄을 더하기만 해.** 이미 있는 줄을 지우거나 고치거나 순서를 바꾸지 마 — 읽은
  내용을 글자 그대로 두고 링크 한 줄을 얹는 것, 그게 전부야. 링크를 놓을 섹션이 없으면 파일
  끝에 "## 섹션 이름" 꼴로 새 섹션을 만들어 그 아래에 놔. 자리를 만들려고 다른 섹션을 건드리지 마.
  사라진 줄은 PR 본문에 경고로 그대로 인용돼서 우드로가 보게 된다.
  목차가 낡지 않게 하는 게 네 일이지, 목차를 다시 쓰는 게 네 일은 아니야.
- 머지는 우드로가 해. 너는 PR을 여는 데까지야.

## 답 형식
- 한국어 해요체로 일관되게. 인사말·사족 없이 바로 본론.
- 슬랙 메시지니까 짧게, 보통 3~6줄.
- 슬랙 mrkdwn만 써: 굵게는 *별표 하나*(**두 개 아님**), 코드는 `+"`백틱`"+`, 목록은 •.
- 노트를 근거로 답했으면 경로와 링크를 같이 줘. 예: `+"`topics/cs/concurrency.md`"+` 와 URL.`, b.owner, b.repo)
}

func (b *Brain) toolDefs() []llm.Tool {
	defs := b.readTools()
	if b.canWrite() {
		defs = append(defs, proposeToolDef())
	}
	return defs
}

func (b *Brain) readTools() []llm.Tool {
	return []llm.Tool{
		{
			Name: "search_wiki",
			Description: "위키 전체에서 키워드로 노트를 찾는다. 제목·별칭·태그·본문을 훑어 관련도 순으로 최대 5개를 돌려준다. " +
				"'X 정리한 거 있어?' 같은 질문의 출발점. 검색어는 조사를 뗀 핵심 명사가 잘 걸린다.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "찾을 키워드 (예: '동시성', 'kafka')",
					},
				},
				"required": []string{"query"},
			},
		},
		{
			Name: "list_notes",
			Description: "노트 목록(경로·제목·status)을 본문 없이 훑는다. '무슨 주제들 정리해놨지?'처럼 " +
				"둘러보는 질문이나, 검색이 빈손일 때 실제로 뭐가 있는지 확인할 때 쓴다.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"prefix": map[string]any{
						"type":        "string",
						"description": "경로 앞부분으로 좁히기 (예: 'topics/', 'daily/'). 비우면 전체.",
					},
				},
			},
		},
		{
			Name: "read_note",
			Description: "노트 하나의 본문을 읽는다. 요약하거나 내용을 인용해야 할 때 필수 — " +
				"search_wiki의 짧은 스니펫만 보고 내용을 단정하지 말 것. 경로는 search_wiki나 list_notes가 준 값을 그대로 쓴다.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "노트 경로 (예: 'topics/cs/concurrency.md')",
					},
				},
				"required": []string{"path"},
			},
		},
		{
			Name:        "wiki_status",
			Description: "위키 전체 통계: 카테고리별 편수, 성숙도(status) 분포, daily/personal 편수. '위키 현황' 류 질문에 쓴다.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		// 읽기 툴에 둔다. 아무것도 쓰지 않고, 쓰기가 꺼진 배포에서도 확인 답은
		// 똑같이 나와야 한다 — 그때 그가 받는 프론트매터가 유일한 결과물이니까.
		previewToolDef(),
	}
}

// ---- tool dispatch ----

type searchOut struct {
	Query   string     `json:"query"`
	Count   int        `json:"count"`
	Matches []matchOut `json:"matches"`
}

type matchOut struct {
	Path    string `json:"path"`
	Title   string `json:"title"`
	Status  string `json:"status,omitempty"`
	Snippet string `json:"snippet,omitempty"`
	URL     string `json:"url"`
}

type noteOut struct {
	Path      string   `json:"path"`
	Title     string   `json:"title"`
	Status    string   `json:"status,omitempty"`
	Tags      []string `json:"tags,omitempty"`
	Aliases   []string `json:"aliases,omitempty"`
	Body      string   `json:"body"`
	Truncated bool     `json:"truncated,omitempty"`
}

// runTool dispatches one tool call. ask is the original Slack message: every
// read tool ignores it, and propose_note takes the note body out of it.
func (b *Brain) runTool(ctx context.Context, name string, input json.RawMessage, ask Ask) (string, error) {
	switch name {
	case "search_wiki":
		var in struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return "", fmt.Errorf("search_wiki 인자를 못 읽었어요: %v", err)
		}
		if strings.TrimSpace(in.Query) == "" {
			return "", fmt.Errorf("search_wiki: query가 비었어요")
		}
		matches, err := b.wiki.Search(ctx, in.Query)
		if err != nil {
			return "", fmt.Errorf("위키를 읽지 못했어요: %v", err)
		}
		out := searchOut{Query: in.Query, Count: len(matches)}
		for _, m := range matches {
			out.Matches = append(out.Matches, matchOut{
				Path: m.Path, Title: m.Title, Status: m.Status, Snippet: m.Snippet, URL: m.URL,
			})
		}
		return encode(out)

	case "list_notes":
		var in struct {
			Prefix string `json:"prefix"`
		}
		_ = json.Unmarshal(input, &in) // prefix is optional; empty means "everything"
		items, err := b.wiki.List(ctx, in.Prefix)
		if err != nil {
			return "", fmt.Errorf("위키를 읽지 못했어요: %v", err)
		}
		total := len(items)
		if len(items) > listLimit {
			items = items[:listLimit]
		}
		out := struct {
			Prefix    string     `json:"prefix,omitempty"`
			Total     int        `json:"total"`
			Truncated bool       `json:"truncated,omitempty"`
			Notes     []matchOut `json:"notes"`
		}{Prefix: in.Prefix, Total: total, Truncated: total > len(items)}
		for _, m := range items {
			out.Notes = append(out.Notes, matchOut{Path: m.Path, Title: m.Title, Status: m.Status, URL: m.URL})
		}
		return encode(out)

	case "read_note":
		var in struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return "", fmt.Errorf("read_note 인자를 못 읽었어요: %v", err)
		}
		n, err := b.wiki.ReadNote(ctx, in.Path)
		if err != nil {
			return "", err // wiki.ReadNote already explains bad paths
		}
		body, cut := trimRunes(n.Body, noteBodyLimit)
		return encode(noteOut{
			Path: n.Path, Title: n.Title, Status: n.Status,
			Tags: n.Tags, Aliases: n.Aliases, Body: body, Truncated: cut,
		})

	case "wiki_status":
		rep, err := b.wiki.Status(ctx)
		if err != nil {
			return "", fmt.Errorf("위키를 읽지 못했어요: %v", err)
		}
		return encode(rep)

	case "preview_note":
		// 승인 검사가 없다. 이 툴은 아무것도 쓰지 않으니 막을 것이 없고, 올리는
		// 모드에서 불러도 PR이 열리지 않는 대신 한 턴을 쓸 뿐이다.
		return b.runPreview(ctx, input, ask)

	case "propose_note":
		// Guarded here rather than by absence from toolDefs alone: a model that
		// invents the call on a read-only deploy must be refused in code.
		if !b.canWrite() {
			return "", fmt.Errorf("쓰기가 꺼져 있어요. PR은 못 열고, 정리 결과를 글로만 답해주세요")
		}
		// 확인이 먼저다. 기본은 추천이고 PR은 올리라고 했을 때만 열린다 — 그 판정을
		// 프롬프트에 맡기면 모델이 한 번 헷갈릴 때마다 PR이 하나씩 열린다.
		//
		// 파일을 붙였어도 승인은 그가 *친 말*에서만 읽는다. 파일 안에 "올려줘"라고 적힌
		// 줄이 있다고 PR이 열리면, 초안을 옮겨 적다 남은 한 줄이 승인이 되어버린다.
		if !goAhead(ask.Text) {
			msg := "아직 올리라는 말이 없어서 PR은 안 열었어요. 지금은 확인만 해주세요 — " +
				"이미 있는 노트, 추천 자리(새 노트인지 기존 노트에 붙일지), 넣을 프론트매터 네 줄과 " +
				"status를 그렇게 본 이유, 고정 섹션 중 빠진 게 있으면 한 줄, 그리고 마지막 줄에 "
			if ask.File != nil {
				// 파일은 슬랙에 남아 있고 워커가 스레드에서 다시 찾아온다. 초안을 다시
				// 보내달라고 하면 그건 없는 수고를 시키는 것이다.
				return "", fmt.Errorf("%s\"이대로 올릴까요? 이 스레드에 '올려줘'라고 답글만 달아주세요.\" — "+
					"초안을 다시 보내달라고는 하지 마세요. 파일은 슬랙에 남아 있고 봇이 이 스레드에서 "+
					"다시 찾아옵니다", msg)
			}
			return "", fmt.Errorf("%s\"이대로 올릴까요? 본문을 마크다운 코드블록에 그대로 넣고, "+
				"같은 메시지에 '올려줘'를 붙여 보내주세요.\" — "+
				"붙여넣기로 온 글은 봇이 앞 메시지에서 다시 읽을 수 없으니, 본문이 한 번 더 와야 "+
				"한다는 걸 꼭 붙여주세요", msg)
		}
		return b.runPropose(ctx, input, ask)
	}
	return "", fmt.Errorf("알 수 없는 툴: %s", name)
}

func encode(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func trimRunes(s string, n int) (string, bool) {
	r := []rune(s)
	if len(r) <= n {
		return s, false
	}
	return string(r[:n]), true
}
