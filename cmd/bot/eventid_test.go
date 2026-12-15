package main

import (
	"testing"

	"github.com/WoodrowDy/memories-wiki-bot/internal/jobs"
	"github.com/WoodrowDy/memories-wiki-bot/internal/slackevents"
)

// 작업 E — event_id가 접수(slackevents) → 게이트웨이(jobs.Job) → 큐 왕복 →
// 워커(brain.Ask.RequestID)까지 이어진다. brain → wikiwrite.Proposal 구간은
// internal/brain의 TestRequestIDReachesTheWriter가 잇는다.
func TestEventIDTravelsFromIntakeToTheBrain(t *testing.T) {
	const envelope = `{"type":"event_callback","event_id":"Ev0E0INTAKE",
	  "event":{"type":"app_mention","channel":"C0E","user":"U0E","text":"<@UBOT> 올려줘","ts":"1765760000.000200"}}`

	ev, ok := slackevents.ParseAppMention(envelope)
	if !ok {
		t.Fatal("envelope did not parse")
	}
	payload, err := newJob(ev).Encode()
	if err != nil {
		t.Fatal(err)
	}
	job, err := jobs.Decode(payload)
	if err != nil {
		t.Fatal(err)
	}
	if got := askFor(job).RequestID; got != "Ev0E0INTAKE" {
		t.Errorf("brain.Ask.RequestID = %q; want the envelope's event_id", got)
	}
}
