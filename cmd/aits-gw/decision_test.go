package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type decisionOut struct {
	ID       string `json:"id"`
	Key      string `json:"key"`
	Owner    string `json:"owner"`
	Executor string `json:"executor"`
	Status   string `json:"status"`
	Question string `json:"question"`
	Options  []struct {
		ID    string `json:"id"`
		Label string `json:"label"`
	} `json:"options"`
	Recommendation struct {
		Option string `json:"option"`
		Why    string `json:"why"`
	} `json:"recommendation"`
	Links []struct {
		Label string `json:"label"`
		URL   string `json:"url"`
	} `json:"links"`
	DueAt     string `json:"due_at"`
	ExpiresAt string `json:"expires_at"`
	Answer    *struct {
		Option string `json:"option"`
		Text   string `json:"text"`
		By     string `json:"by"`
		Via    string `json:"via"`
	} `json:"answer"`
	ClosedReason string            `json:"closed_reason"`
	ExecutedAt   string            `json:"executed_at"`
	Result       string            `json:"result"`
	Version      int               `json:"version"`
	AnswerSeq    int               `json:"answer_seq"`
	ToldAt       string            `json:"told_at"`
	Item         string            `json:"item"`
	Extensions   int               `json:"extensions"`
	Urgent       bool              `json:"urgent"`
	History      []json.RawMessage `json:"history"`
}

type decisionResult struct {
	Status    string         `json:"status"`
	Decision  decisionOut    `json:"decision"`
	Decisions []*decisionOut `json:"decisions"`
}

func (h *home) decision(args ...string) decisionResult {
	h.t.Helper()
	out := h.run(append([]string{"decision"}, append(args, "--json")...)...)
	var r decisionResult
	if err := json.Unmarshal([]byte(out.stdout), &r); err != nil || out.code != 0 {
		h.t.Fatalf("decision %v: code=%d stdout=%q stderr=%q", args, out.code, out.stdout, out.stderr)
	}
	return r
}

var openArgs = []string{"open", "--owner", "invest-lead", "--key", "invest-lead#I12", "--raised-by", "book-v2-fix",
	"--question", "Move the live book to the new broker?", "--option", "a=Move now", "--option", "b=Wait a month",
	"--recommend", "b", "--why", "Fills are still being checked", "--link", "report=https://example.com/r", "--due", "1h"}

// TestDecisions runs #188 and #200: open (untold, the super-agent told to
// tell the user), update by key, told, answer (queued to the executor and
// delivered by wait), executing with the answer read, executed, withdraw,
// show and list.
func TestDecisions(t *testing.T) {
	h := newHome(t)
	r := h.decision(openArgs...)
	d := r.Decision
	if r.Status != "opened" || !strings.HasPrefix(d.ID, "dec-") || d.Status != "untold" || d.Executor != "invest-lead" ||
		len(d.Options) != 2 || d.Recommendation.Option != "b" || len(d.Links) != 1 || d.DueAt == "" || d.ExpiresAt != "" {
		t.Fatalf("open = %+v", r)
	}
	// The same key again updates it.
	again := append([]string{}, openArgs...)
	for i, a := range again {
		if a == "Move the live book to the new broker?" {
			again[i] = "Move the live book to the new broker in January?"
		}
	}
	u := h.decision(again...)
	if u.Status != "updated" || u.Decision.ID != d.ID || !strings.HasSuffix(u.Decision.Question, "in January?") {
		t.Errorf("open with the same key = %+v", u)
	}
	// No key: the question's hash, folding case and space.
	q1 := h.decision("open", "--owner", "game-lead", "--raised-by", "game-lead", "--question", "Ship  the demo?", "--why", "It is ready")
	q2 := h.decision("open", "--owner", "game-lead", "--raised-by", "game-lead", "--question", "ship the DEMO?", "--why", "Still ready")
	if q1.Status != "opened" || q2.Status != "updated" || q2.Decision.ID != q1.Decision.ID || !strings.HasPrefix(q1.Decision.Key, "q-") {
		t.Errorf("open without --key: %+v then %+v", q1, q2)
	}

	// The super-agent is told to tell the user, and does.
	tell := h.wait("--route", "super-agent", "--where", "decision="+d.ID, "--timeout", "2s")
	if tell.Event == nil || tell.Event.Kind != "decision.to_tell" || tell.Event.Payload["decision"] != d.ID || tell.Urgent {
		t.Fatalf("super-agent got %+v", tell)
	}
	wantError(t, "told by a lead", h.run("decision", "told", d.ID, "--by", "invest-lead", "--json"), 1, "not_allowed")
	if told := h.decision("told", d.ID, "--by", "super-agent"); told.Decision.Status != "told" || told.Decision.ToldAt == "" {
		t.Errorf("told = %+v", told)
	}

	wantError(t, "answer a bad option", h.run("decision", "answer", d.ID, "--option", "z", "--json"), 2, "invalid_input")
	wantError(t, "answer nothing", h.run("decision", "answer", d.ID, "--json"), 2, "invalid_input")
	wantError(t, "executing before the answer", h.run("decision", "executing", d.ID, "--by", "invest-lead", "--seq", "1", "--json"), 1, "not_answered")
	a := h.decision("answer", d.ID, "--option", "a", "--text", "go ahead", "--via", "chat")
	if a.Status != "answered" || a.Decision.Status != "answered" || a.Decision.Answer == nil || a.Decision.AnswerSeq != 1 ||
		a.Decision.Answer.Option != "a" || a.Decision.Answer.By != "user" || a.Decision.Answer.Via != "chat" {
		t.Errorf("answer = %+v", a)
	}
	// The user changes their mind before the owner acts on it.
	a2 := h.decision("answer", d.ID, "--option", "b", "--via", "chat")
	if a2.Decision.AnswerSeq != 2 || a2.Decision.Answer.Option != "b" || a2.Decision.Status != "answered" {
		t.Errorf("second answer = %+v", a2)
	}

	// Both answers reach the executor through its queue; acting on the
	// first is refused as stale.
	w := h.next("invest-lead")
	if w.SourceID != d.ID+"@4>invest-lead" || w.Event.Kind != "decision.answered" ||
		!strings.Contains(w.Event.Payload["answer"], `"option":"a"`) || w.Event.Payload["answer_seq"] != "1" {
		t.Fatalf("first answer delivery = %+v", w)
	}
	wantError(t, "act on the first answer", h.run("ack", w.Delivery, "--token", w.Token, "--executing", d.ID, "--seq", "1", "--json"), 1, "stale_answer")
	if out := h.run("ack", w.Delivery, "--token", w.Token, "--no-follow-up", "superseded by answer 2", "--json"); out.code != 0 {
		t.Errorf("ack the stale answer: %q", out.stderr)
	}
	w2 := h.next("invest-lead")
	if w2.Event.Payload["answer_seq"] != "2" {
		t.Fatalf("second answer delivery = %+v", w2)
	}
	out := h.run("ack", w2.Delivery, "--token", w2.Token, "--executing", d.ID, "--seq", "2", "--json")
	var acked deliveryOut
	decode(t, out.stdout, &acked)
	if out.code != 0 || acked.FollowUp["item"] != d.ID {
		t.Fatalf("ack --executing = %+v (%q)", acked, out.stderr)
	}
	// An answer while executing is recorded and sent on; the owner decides.
	if re := h.decision("answer", d.ID, "--text", "actually wait"); re.Decision.Status != "executing" || re.Decision.AnswerSeq != 3 {
		t.Errorf("answer while executing = %+v", re)
	}
	h.next("invest-lead")
	wantError(t, "withdraw executing", h.run("decision", "withdraw", d.ID, "--by", "x", "--reason", "y", "--json"), 1, "not_open")
	e := h.decision("executed", d.ID, "--by", "invest-lead", "--result", "https://example.com/pr/1")
	if e.Status != "executed" || e.Decision.Status != "executed" || e.Decision.ExecutedAt == "" || e.Decision.Result != "https://example.com/pr/1" {
		t.Errorf("executed = %+v", e)
	}
	wantError(t, "executed twice", h.run("decision", "executed", d.ID, "--by", "invest-lead", "--json"), 1, "not_executing")
	// The super-agent told the user, so it hears how it ended.
	if res := h.wait("--route", "super-agent", "--where", "decision="+d.ID, "--timeout", "2s"); res.Event.Kind != "decision.result" || res.Role != "fyi" || res.Event.Payload["status"] != "executed" {
		t.Errorf("super-agent result = %+v", res)
	}
	// A late answer is refused but recorded, and the super-agent is told.
	wantError(t, "late answer", h.run("decision", "answer", d.ID, "--text", "no", "--json"), 1, "not_open")
	if late := h.wait("--route", "super-agent", "--where", "decision="+d.ID, "--timeout", "2s"); late.Event.Kind != "decision.late_answer" || late.Role != "owner" ||
		!strings.Contains(late.Event.Payload["answer"], `"text":"no"`) {
		t.Errorf("late answer delivery = %+v", late)
	}

	wd := h.decision("withdraw", q1.Decision.ID, "--by", "game-lead", "--reason", "shipped anyway")
	if wd.Status != "withdrawn" || wd.Decision.ClosedReason != "shipped anyway" {
		t.Errorf("withdraw = %+v", wd)
	}
	// Ask again, superseding the withdrawn one.
	s := h.decision("open", "--owner", "game-lead", "--raised-by", "game-lead", "--question", "Ship the demo?", "--why", "Asked again", "--supersedes", q1.Decision.ID)
	if s.Status != "opened" || s.Decision.ID == q1.Decision.ID {
		t.Errorf("open superseding = %+v", s)
	}

	show := h.decision("show", d.ID)
	// opened, updated, told, three answers, executing, executed, late answer
	if len(show.Decision.History) != 9 {
		t.Errorf("history has %d entries, want 9: %s", len(show.Decision.History), show.Decision.History)
	}
	if l := h.decision("list"); len(l.Decisions) != 1 || l.Decisions[0].ID != s.Decision.ID {
		t.Errorf("list = %+v, want only the open one", l.Decisions)
	}
	if l := h.decision("list", "--status", "all", "--owner", "game-lead"); len(l.Decisions) != 2 {
		t.Errorf("list --status all --owner game-lead has %d, want 2", len(l.Decisions))
	}
	if l := h.decision("list", "--due"); len(l.Decisions) != 0 {
		t.Errorf("list --due = %+v, want none due yet", l.Decisions)
	}
	h.decision("open", "--owner", "game-lead", "--key", "soon", "--raised-by", "game-lead", "--question", "Now?", "--why", "Because", "--due", "1ms")
	time.Sleep(5 * time.Millisecond)
	if l := h.decision("list", "--due"); len(l.Decisions) != 1 || l.Decisions[0].Key != "soon" {
		t.Errorf("list --due = %+v, want soon", l.Decisions)
	}
	text := h.run("decision", "list", "--owner", "game-lead")
	if !strings.Contains(text.stdout, "Now?") || !strings.Contains(text.stdout, "why: Because") {
		t.Errorf("text list = %q", text.stdout)
	}
}

// TestDecisionExpires runs #200's expiry: an untold decision never expires;
// once told it expires, with at least an hour from the telling, and its
// result reaches the executor and, as fyi, the super-agent.
func TestDecisionExpires(t *testing.T) {
	h := newHome(t)
	s := h.serve()
	d := h.decision("open", "--owner", "content-lead", "--executor", "post-worker", "--raised-by", "content-lead",
		"--question", "Post today?", "--why", "Slot is free", "--expires", "300ms", "--urgent").Decision
	if tell := h.next("super-agent"); !tell.Urgent || tell.Event.Kind != "decision.to_tell" {
		t.Errorf("urgent to_tell = %+v", tell)
	}
	time.Sleep(time.Second)
	if st := h.decision("show", d.ID).Decision.Status; st != "untold" {
		t.Fatalf("an untold decision past its expiry is %s", st)
	}
	told := h.decision("told", d.ID, "--by", "super-agent").Decision
	if told.ExpiresAt <= time.Now().Add(50*time.Minute).UTC().Format("2006-01-02T15:04:05") {
		t.Errorf("told did not give an hour: expires %s", told.ExpiresAt)
	}
	h.decision("extend", d.ID, "--by", "content-lead", "--expires", "200ms", "--reason", "decide today")
	eventually(t, "the decision to expire", func() bool { return h.decision("show", d.ID).Decision.Status == "expired" })
	for _, route := range []string{"post-worker", "content-lead"} {
		if w := h.next(route); w.Event.Kind != "decision.result" || w.Event.Payload["status"] != "expired" {
			t.Errorf("%s got %+v", route, w)
		}
	}
	if w := h.next("super-agent"); w.Role != "fyi" || w.Event.Payload["status"] != "expired" {
		t.Errorf("super-agent got %+v", w)
	}
	s.stop(t)
}

// TestDecisionItem runs #200's tie to items: a decision of an item is
// withdrawn when the item closes, and moves with it when it is transferred.
func TestDecisionItem(t *testing.T) {
	h := newHome(t)
	it := h.item("open", "--owner", "lead-a", "--key", "task:ship:x", "--title", "Ship X", "--by", "lead-a", "--due", "24h").Item
	d1 := h.decision("open", "--owner", "lead-a", "--raised-by", "lead-a", "--question", "Merge PR 1?", "--why", "green", "--item", it.ID).Decision
	h.item("transfer", it.ID, "--by", "lead-a", "--to", "lead-b", "--reason", "lead-b owns X", "--version", "1")
	if m := h.decision("show", d1.ID).Decision; m.Owner != "lead-b" || m.Executor != "lead-b" || m.Item != it.ID {
		t.Errorf("decision after the transfer = %+v", m)
	}
	h.item("done", it.ID, "--by", "lead-b", "--result", "shipped", "--version", "2")
	if w := h.decision("show", d1.ID).Decision; w.Status != "withdrawn" || !strings.Contains(w.ClosedReason, it.ID) {
		t.Errorf("decision after the item closed = %+v", w)
	}
	wantError(t, "unknown item", h.run("decision", "open", "--owner", "a", "--raised-by", "a", "--question", "Q?", "--why", "w", "--item", "item-none", "--json"), 2, "invalid_input")
}

func TestDecisionInvalid(t *testing.T) {
	h := newHome(t)
	base := []string{"decision", "open", "--owner", "a", "--raised-by", "b", "--question", "Q?"}
	for name, extra := range map[string][]string{
		"no why":               {},
		"recommend no options": {"--why", "w", "--recommend", "x"},
		"recommend unknown":    {"--why", "w", "--option", "x=X", "--recommend", "y"},
		"no recommend":         {"--why", "w", "--option", "x=X"},
		"option twice":         {"--why", "w", "--option", "x=X", "--option", "x=Y", "--recommend", "x"},
		"option not pair":      {"--why", "w", "--option", "x"},
		"link not pair":        {"--why", "w", "--link", "nourl"},
		"due after expires":    {"--why", "w", "--due", "2h", "--expires", "1h"},
		"bad owner":            {"--why", "w", "--owner", "A B"},
		"argument":             {"--why", "w", "extra"},
	} {
		wantError(t, name, h.run(append(append(append([]string{}, base...), extra...), "--json")...), 2, "invalid_input")
	}
	wantError(t, "no owner", h.run("decision", "open", "--raised-by", "b", "--question", "Q?", "--why", "w", "--json"), 2, "invalid_input")
	wantError(t, "supersedes unknown", h.run(append(append([]string{}, base...), "--why", "w", "--supersedes", "dec-nope", "--json")...), 1, "decision_not_found")
	open := h.decision("open", "--owner", "a", "--raised-by", "b", "--question", "Q?", "--why", "w").Decision
	wantError(t, "supersedes open", h.run("decision", "open", "--owner", "a", "--key", "k2", "--raised-by", "b", "--question", "Q2?", "--why", "w", "--supersedes", open.ID, "--json"), 2, "invalid_input")
	wantError(t, "show unknown", h.run("decision", "show", "dec-nope", "--json"), 1, "decision_not_found")
	wantError(t, "list bad status", h.run("decision", "list", "--status", "closed", "--json"), 2, "invalid_input")
	wantError(t, "executing without seq", h.run("decision", "executing", open.ID, "--by", "a", "--json"), 2, "invalid_input")
	wantError(t, "ack executing without seq", h.run("ack", "d-x", "--executing", open.ID, "--json"), 2, "invalid_input")
	wantError(t, "decline before an answer", h.run("decision", "decline", open.ID, "--by", "a", "--reason", "no", "--json"), 1, "not_answered")
	wantError(t, "withdraw no reason", h.run("decision", "withdraw", open.ID, "--by", "b", "--json"), 2, "invalid_input")
}
