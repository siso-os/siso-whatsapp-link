package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestOutboxCancelQueuedItemAndDispatcherSkips(t *testing.T) {
	e := newGateEnv(t, nil)
	e.at(23, 30, 0)
	code, out := e.proactive("Morning update for the group.", "cancel:v1")
	e.mustCode(code, out, 202, "queue")
	qid, _ := out["qid"].(string)
	if qid == "" {
		t.Fatalf("missing qid in 202 response: %v", out)
	}

	// Main API token cancels the queued item.
	w := do(e.h, "DELETE", "/outbox/"+qid, tok, "")
	if w.Code != 200 {
		t.Fatalf("DELETE /outbox/%s: got %d %s, want 200", qid, w.Code, w.Body)
	}
	var resp struct {
		OK    bool   `json:"ok"`
		ID    string `json:"id"`
		State string `json:"state"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v (%s)", err, w.Body)
	}
	if !resp.OK || resp.ID != qid || resp.State != "cancelled" {
		t.Fatalf("unexpected cancel response: %+v", resp)
	}

	// Audit row is preserved (not hard-deleted) with words zeroed.
	var state, why string
	var bodyEnc []byte
	if err := e.st.db.QueryRow(`SELECT state, why, body_enc FROM outbox WHERE qid=?`, qid).Scan(&state, &why, &bodyEnc); err != nil {
		t.Fatalf("audit row missing after cancel: %v", err)
	}
	if state != "cancelled" || bodyEnc != nil || why == "" {
		t.Errorf("audit row after cancel: state=%q why=%q body_enc_nil=%v", state, why, bodyEnc == nil)
	}

	// Outbox stats show 0 queued and 1 cancelled.
	var stats OutboxStats
	json.Unmarshal(do(e.h, "GET", "/outbox", tok, "").Body.Bytes(), &stats)
	if stats.Queued != 0 || stats.Cancelled != 1 {
		t.Errorf("outbox stats after cancel: %+v", stats)
	}

	// Dispatcher skips cancelled item after quiet hours end.
	e.at(8, 0, 1)
	if n := e.api.DrainOutbox(context.Background(), e.now); n != 0 || len(e.fl.sent) != 0 {
		t.Fatalf("dispatcher sent cancelled item: n=%d sent=%d", n, len(e.fl.sent))
	}

	// Re-cancelling an already-terminal item returns 409 without mutating it.
	w2 := do(e.h, "DELETE", "/outbox/"+qid, tok, "")
	if w2.Code != 409 {
		t.Fatalf("second DELETE /outbox/%s: got %d %s, want 409", qid, w2.Code, w2.Body)
	}
}

func TestOutboxCancelHeldItem(t *testing.T) {
	e := newGateEnv(t, nil)
	e.at(23, 0, 0)
	code, out := e.proactive("Held morning update.", "cancel-held:v1")
	e.mustCode(code, out, 202, "queue")
	qid, _ := out["qid"].(string)

	// Pause chat and run drainer so row is held (still state='queued', why='paused').
	e.at(8, 0, 1)
	e.st.Pause(grp2, "test")
	if n := e.api.DrainOutbox(context.Background(), e.now); n != 0 {
		t.Fatalf("drained into paused chat: %d", n)
	}

	w := do(e.h, "DELETE", "/outbox/"+qid, tok, "")
	if w.Code != 200 {
		t.Fatalf("DELETE held outbox item: got %d %s, want 200", w.Code, w.Body)
	}

	// Unpause and drain: must never send.
	e.st.Unpause(grp2)
	e.now = e.now.Add(pauseHoldFor + outboxTick)
	if n := e.api.DrainOutbox(context.Background(), e.now); n != 0 || len(e.fl.sent) != 0 {
		t.Fatalf("dispatcher sent cancelled held item: n=%d sent=%d", n, len(e.fl.sent))
	}
}

func TestOutboxCancelAlreadySentReturns409WithoutMutating(t *testing.T) {
	e := newGateEnv(t, nil)
	e.at(23, 30, 0)
	code, out := e.proactive("Already sent morning card.", "cancel-sent:v1")
	e.mustCode(code, out, 202, "queue")
	qid, _ := out["qid"].(string)

	e.at(7, 31, 1)
	if n := e.api.DrainOutbox(context.Background(), e.now); n != 1 {
		t.Fatalf("expected drain to send 1, got %d", n)
	}

	var sentIDBefore string
	e.st.db.QueryRow(`SELECT sent_id FROM outbox WHERE qid=?`, qid).Scan(&sentIDBefore)
	if sentIDBefore == "" {
		t.Fatalf("expected non-empty sent_id")
	}

	w := do(e.h, "DELETE", "/outbox/"+qid, tok, "")
	if w.Code != 409 {
		t.Fatalf("DELETE already-sent outbox item: got %d %s, want 409", w.Code, w.Body)
	}

	var stateAfter, sentIDAfter string
	e.st.db.QueryRow(`SELECT state, sent_id FROM outbox WHERE qid=?`, qid).Scan(&stateAfter, &sentIDAfter)
	if stateAfter != "sent" || sentIDAfter != sentIDBefore {
		t.Errorf("already-sent row mutated: state=%q sent_id=%q (want sent, %q)", stateAfter, sentIDAfter, sentIDBefore)
	}
}

func TestOutboxCancelUnknownIDReturns404(t *testing.T) {
	e := newGateEnv(t, nil)
	w := do(e.h, "DELETE", "/outbox/q0000000000000000", tok, "")
	if w.Code != 404 {
		t.Fatalf("DELETE unknown outbox id: got %d %s, want 404", w.Code, w.Body)
	}
}

func TestOutboxCancelAuthAndAgentTokenReturns403(t *testing.T) {
	e := newGateEnv(t, nil)
	e.at(23, 30, 0)
	code, out := e.proactive("Queued item protected from agent cancel.", "cancel-auth:v1")
	e.mustCode(code, out, 202, "queue")
	qid, _ := out["qid"].(string)

	// Agent token must receive 403.
	w := do(e.h, "DELETE", "/outbox/"+qid, atok, "")
	if w.Code != 403 {
		t.Fatalf("agent DELETE /outbox/%s: got %d %s, want 403", qid, w.Code, w.Body)
	}

	// Unauthenticated must receive 401.
	w401 := do(e.h, "DELETE", "/outbox/"+qid, "", "")
	if w401.Code != 401 {
		t.Fatalf("unauth DELETE /outbox/%s: got %d %s, want 401", qid, w401.Code, w401.Body)
	}

	// Row must still be queued.
	var state string
	e.st.db.QueryRow(`SELECT state FROM outbox WHERE qid=?`, qid).Scan(&state)
	if state != "queued" {
		t.Errorf("state changed after rejected cancel: %q", state)
	}

	// pathShape hides qid in access logs.
	if got := pathShape("/outbox/" + qid); strings.Contains(got, qid) || got != "/outbox/<id>" {
		t.Errorf("pathShape(%q) = %q, want /outbox/<id>", "/outbox/"+qid, got)
	}
}
