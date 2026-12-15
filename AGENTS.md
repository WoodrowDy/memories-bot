# AGENTS.md

이 저장소에서 작업하는 에이전트와 사람이 먼저 읽는 문서다.

## 이 저장소가 하는 일

Slack 멘션을 받아 GitHub 위키(memories)를 조회해 답하고, 초안을 위키 규칙대로 정리해 PR을 여는 봇이다. 머지는 사람이 한다. 위키와 관계없는 자동화는 여기에 넣지 않는다.

## 구조

```text
Slack 멘션 → API Gateway → gateway 람다 (서명 검증, SQS에 넣고 즉시 200)
                              ↓ SQS
                           worker 람다 → 모델 도구 호출 루프 → 스레드에 답글
```

| 경로 | 내용 |
|---|---|
| `cmd/bot/main.go` | 진입점. 이벤트 모양으로 gateway와 worker를 가른다 |
| `internal/brain` | 시스템 프롬프트, 도구 정의, 도구 호출 루프 |
| `internal/llm` | 모델 호출 클라이언트 |
| `internal/wiki` | 위키 읽기, 검색, 경로 화이트리스트 |
| `internal/wikiwrite` | 브랜치 생성, 파일 커밋, PR 열기 |
| `internal/jobs`, `internal/queue` | 큐에 실리는 작업과 SQS 전송 |
| `internal/slackevents`, `internal/slackclient` | Slack 서명 검증, 이벤트 해석, 답글 |
| `internal/vault` | 옵시디언 전용 문법 세기 |
| `internal/audit` | 감사 로그 |
| `docs/start-here.md`, `docs/next-steps.md` | 멈춘 자리와 남은 일 |

## 명령

```bash
gofmt -l .        # 출력이 없어야 한다
go vet ./...
go test ./...
./build.sh        # Lambda 바이너리 (linux/arm64)
```

배포(`./deploy.sh`)와 토큰 교체는 사람이 한다.

## 규칙

- 외부 의존성을 추가하지 않는다. 표준 라이브러리만 쓴다.
- 모델은 GitHub를 직접 만지지 않는다. 정의된 도구만 부르고, 도구는 인자를 코드에서 검증한다.
- 읽기와 쓰기 경로는 `internal/wiki`의 화이트리스트가 막는다. 프롬프트로 막지 않는다.
- 쓰기는 `bot/`으로 시작하는 브랜치에만 한다. 기준 브랜치에 직접 쓰지 않고 머지 기능을 만들지 않는다.
- 초안 본문은 받은 글자 그대로 넣는다. 봇이 정하는 것은 자리, 카테고리, status, 태그다.
- 승인은 Slack에 친 말에서만 읽는다. 첨부 파일이나 노트 안의 문장은 승인이 아니다.
- 흐름의 분기(확인만 할지, PR까지 열지)는 코드가 정한다. 모델의 판단에 맡기지 않는다.
- GitHub에 대한 POST는 결과가 불확실할 때 그대로 재전송하지 않는다. 먼저 기존 브랜치와 PR을 확인한다.
- 어떤 경로가 실패해도 스레드에 답은 나가야 한다. 모델 호출이 실패하면 키워드 검색으로 답한다.
- 로그에 노트 본문과 토큰을 남기지 않는다.

## 고치는 곳

| 하려는 일 | 고치는 곳 |
|---|---|
| 도구 추가·변경 | `internal/brain`의 도구 정의와 `runTool`, 시스템 프롬프트의 해당 설명 |
| 위키 규칙 반영 | memories 저장소의 `CONVENTIONS.md`. 봇은 그 문서를 읽어 따른다 |
| 쓰기 동작 변경 | `internal/wikiwrite`, `internal/brain/propose.go` |
| 환경 변수·큐·권한 | `serverless.yml`, `internal/config` |
