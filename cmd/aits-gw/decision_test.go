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

// TestDecisions runs #188: open, update by key, answer (queued to the
// executor and delivered by wait), executed, withdraw, show and list.
func TestDecisions(t *testing.T) {
	h := newHome(t)
	r := h.decision(openArgs...)
	d := r.Decision
	if r.Status != "opened" || !strings.HasPrefix(d.ID, "dec-") || d.Status != "open" || d.Executor != "invest-lead" ||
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

	wantError(t, "answer a bad option", h.run("decision", "answer", d.ID, "--option", "z", "--json"), 2, "invalid_input")
	wantError(t, "answer nothing", h.run("decision", "answer", d.ID, "--json"), 2, "invalid_input")
	wantError(t, "executed before the answer", h.run("decision", "executed", d.ID, "--by", "invest-lead", "--json"), 1, "not_answered")
	a := h.decision("answer", d.ID, "--option", "a", "--text", "go ahead", "--via", "chat")
	if a.Status != "answered" || a.Decision.Status != "answered" || a.Decision.Answer == nil ||
		a.Decision.Answer.Option != "a" || a.Decision.Answer.By != "user" || a.Decision.Answer.Via != "chat" {
		t.Errorf("answer = %+v", a)
	}
	wantError(t, "answer again", h.run("decision", "answer", d.ID, "--option", "b", "--json"), 1, "not_open")
	wantError(t, "withdraw answered", h.run("decision", "withdraw", d.ID, "--by", "x", "--reason", "y", "--json"), 1, "not_open")

	// The answer reaches the executor through its queue.
	w := h.wait("--route", "invest-lead", "--timeout", "2s")
	if w.Status != "delivered" || w.SourceID != d.ID || w.Event == nil || w.Event.Kind != "decision.answered" ||
		!strings.Contains(w.Event.Payload["answer"], `"option":"a"`) || w.Event.Payload["question"] == "" {
		t.Fatalf("wait = %+v", w)
	}
	out := h.run("ack", w.Delivery, "--json")
	if out.code != 0 {
		t.Errorf("ack: %q", out.stdout)
	}
	e := h.decision("executed", d.ID, "--by", "invest-lead", "--result", "https://example.com/pr/1")
	if e.Status != "executed" || e.Decision.ExecutedAt == "" || e.Decision.Result != "https://example.com/pr/1" {
		t.Errorf("executed = %+v", e)
	}
	wantError(t, "executed twice", h.run("decision", "executed", d.ID, "--by", "invest-lead", "--json"), 1, "not_answered")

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
	if len(show.Decision.History) != 4 { // opened, updated, answered, executed
		t.Errorf("history has %d entries, want 4: %s", len(show.Decision.History), show.Decision.History)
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

// TestDecisionExpires checks that serve marks an open decision past
// --expires expired and queues decision.expired to its executor.
func TestDecisionExpires(t *testing.T) {
	h := newHome(t)
	s := h.serve()
	d := h.decision("open", "--owner", "content-lead", "--executor", "post-worker", "--raised-by", "content-lead",
		"--question", "Post today?", "--why", "Slot is free", "--expires", "300ms").Decision
	eventually(t, "the decision to expire", func() bool { return h.decision("show", d.ID).Decision.Status == "expired" })
	w := h.wait("--route", "post-worker", "--timeout", "2s")
	if w.Event == nil || w.Event.Kind != "decision.expired" || w.SourceID != d.ID {
		t.Errorf("wait = %+v, want decision.expired", w)
	}
	wantError(t, "answer expired", h.run("decision", "answer", d.ID, "--text", "yes", "--json"), 1, "not_open")
	s.stop(t)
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
	wantError(t, "withdraw no reason", h.run("decision", "withdraw", open.ID, "--by", "b", "--json"), 2, "invalid_input")
}
