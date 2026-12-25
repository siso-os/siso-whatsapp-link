package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

func TestPollOptionHashResolutionVoteUpsertAndSealing(t *testing.T) {
	st, _, _, _ := setup(t, true)
	pollID := "POLL_MSG_001"
	opts := []string{"Batch A (next 3)", "Batch B (next 4)", "Hold"}
	if err := st.SavePoll(grp, pollID, "Which batch next?", opts, 1, 1796770000); err != nil {
		t.Fatalf("SavePoll: %v", err)
	}

	gotPoll, ok := st.GetPoll(grp, pollID)
	if !ok || gotPoll.Question != "Which batch next?" || len(gotPoll.Options) != 3 {
		t.Fatalf("GetPoll mismatch: ok=%v poll=%+v", ok, gotPoll)
	}

	// Verify question and options are sealed at rest (not plaintext in SQLite).
	var rawQ, rawO []byte
	if err := st.db.QueryRow(`SELECT question_enc, options_enc FROM polls WHERE chat=? AND id=?`, grp, pollID).Scan(&rawQ, &rawO); err != nil {
		t.Fatalf("query sealed poll: %v", err)
	}
	if bytes.Contains(rawQ, []byte("Which batch")) || bytes.Contains(rawO, []byte("Batch A")) {
		t.Fatalf("poll question/options leaked in plaintext at rest")
	}

	h0 := sha256.Sum256([]byte(opts[0]))
	h1 := sha256.Sum256([]byte(opts[1]))
	unknown := sha256.Sum256([]byte("Not In List"))
	if _, err := resolvePollOptions(gotPoll.Options, gotPoll.Selectable, [][]byte{h0[:], unknown[:]}); err != ErrPollInvalidOption {
		t.Fatalf("resolvePollOptions unknown hash = %v, want ErrPollInvalidOption", err)
	}
	resolved0, err := resolvePollOptions(gotPoll.Options, gotPoll.Selectable, [][]byte{h0[:]})
	if err != nil || len(resolved0) != 1 || resolved0[0] != opts[0] {
		t.Fatalf("resolvePollOptions valid = (%v, %v), want [%q]", resolved0, err, opts[0])
	}

	// First vote: Batch A
	if err := st.SavePollVote(grp, pollID, alice, "Alice", resolved0, 1796770010); err != nil {
		t.Fatalf("SavePollVote #1: %v", err)
	}
	// Verify selected options are sealed at rest.
	var rawSel []byte
	if err := st.db.QueryRow(`SELECT selected_enc FROM poll_votes WHERE chat=? AND poll_id=? AND voter=?`, grp, pollID, alice).Scan(&rawSel); err != nil {
		t.Fatalf("query sealed vote: %v", err)
	}
	if bytes.Contains(rawSel, []byte("Batch A")) {
		t.Fatalf("poll vote selection leaked in plaintext at rest")
	}

	// Changed vote (upsert replaces old selection cleanly)
	resolved2, err := resolvePollOptions(gotPoll.Options, gotPoll.Selectable, [][]byte{h1[:]})
	if err != nil {
		t.Fatalf("resolvePollOptions #2: %v", err)
	}
	if err := st.SavePollVote(grp, pollID, alice, "Alice", resolved2, 1796770020); err != nil {
		t.Fatalf("SavePollVote #2: %v", err)
	}
	votes, tally := st.PollVotes(grp, pollID)
	if len(votes) != 1 || len(votes[0].Selected) != 1 || votes[0].Selected[0] != opts[1] {
		t.Fatalf("unexpected votes after upsert: %+v", votes)
	}
	if tally[opts[0]] != 0 || tally[opts[1]] != 1 {
		t.Fatalf("unexpected tally: %+v", tally)
	}

	// Un-vote (empty selection clears tally)
	if err := st.SavePollVote(grp, pollID, alice, "Alice", []string{}, 1796770030); err != nil {
		t.Fatalf("SavePollVote unvote: %v", err)
	}
	_, tally2 := st.PollVotes(grp, pollID)
	if len(tally2) != 0 {
		t.Fatalf("expected empty tally after unvote, got %+v", tally2)
	}
}

func TestExtractPollCreationV1V2AndV3(t *testing.T) {
	makePC := func(name string) *waE2E.PollCreationMessage {
		return &waE2E.PollCreationMessage{
			Name: proto.String(name),
			Options: []*waE2E.PollCreationMessage_Option{
				{OptionName: proto.String("Yes")},
				{OptionName: proto.String("Hold")},
			},
			SelectableOptionsCount: proto.Uint32(1),
		}
	}
	cases := []*waE2E.Message{
		{PollCreationMessage: makePC("V1 poll")},
		{PollCreationMessageV2: makePC("V2 poll")},
		{PollCreationMessageV3: makePC("V3 poll")},
	}
	for _, msg := range cases {
		q, opts, sel, ok := extractPollCreation(msg)
		if !ok || q == "" || sel != 1 || len(opts) != 2 || opts[0] != "Yes" {
			t.Fatalf("extractPollCreation failed: ok=%v q=%q opts=%v sel=%d", ok, q, opts, sel)
		}
		txt, kind, _, _ := describe(msg)
		if kind != "poll" || txt != q {
			t.Fatalf("describe(%q) = (%q, %q), want (%q, poll)", q, txt, kind, q)
		}
	}
}

func TestPollVotesAndListEndpointsScopeAndRoundTrip(t *testing.T) {
	st, _, h := setupAgent(t, true, grp2)

	// Send poll via POST /group/poll and verify it is persisted automatically
	wPost := do(h, "POST", "/group/poll", tok, pollBody(grp2, ""))
	if wPost.Code != 200 {
		t.Fatalf("POST /group/poll got %d: %s", wPost.Code, wPost.Body.String())
	}
	var postResp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(wPost.Body.Bytes(), &postResp); err != nil || postResp.ID == "" {
		t.Fatalf("unexpected POST /group/poll response: %s", wPost.Body.String())
	}

	if err := st.SavePollVote(grp2, postResp.ID, alice, "Alice", []string{"Yes"}, 1796770110); err != nil {
		t.Fatal(err)
	}

	// Main token reads votes -> 200
	w := do(h, "GET", "/chats/"+grp2+"/polls/"+postResp.ID+"/votes", tok, "")
	if w.Code != 200 {
		t.Fatalf("main token got %d: %s", w.Code, w.Body.String())
	}
	var body struct {
		Poll  PollRecord       `json:"poll"`
		Votes []PollVoteRecord `json:"votes"`
		Tally map[string]int   `json:"tally"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Poll.Question != "Is Friday good for the demo?" || len(body.Votes) != 1 || body.Tally["Yes"] != 1 {
		t.Fatalf("unexpected votes response: %+v", body)
	}

	// Agent token reads votes and poll list on its bound group -> 200
	if w2 := do(h, "GET", "/chats/"+grp2+"/polls/"+postResp.ID+"/votes", atok, ""); w2.Code != 200 {
		t.Fatalf("agent token bound group votes got %d: %s", w2.Code, w2.Body.String())
	}
	wList := do(h, "GET", "/chats/"+grp2+"/polls", atok, "")
	if wList.Code != 200 {
		t.Fatalf("agent token bound group list got %d: %s", wList.Code, wList.Body.String())
	}
	var listResp struct {
		Polls []PollSummary `json:"polls"`
	}
	if err := json.Unmarshal(wList.Body.Bytes(), &listResp); err != nil || len(listResp.Polls) != 1 || listResp.Polls[0].Tally["Yes"] != 1 {
		t.Fatalf("unexpected poll list response: %s", wList.Body.String())
	}

	// Agent token refused on unbound group and DM -> 403
	if w3 := do(h, "GET", "/chats/"+grp+"/polls/"+postResp.ID+"/votes", atok, ""); w3.Code != 403 {
		t.Fatalf("agent token unbound group got %d, want 403", w3.Code)
	}
	if w4 := do(h, "GET", "/chats/"+alice+"/polls", atok, ""); w4.Code != 403 {
		t.Fatalf("agent token DM polls list got %d, want 403", w4.Code)
	}

	// Unknown poll returns 404
	if w5 := do(h, "GET", "/chats/"+grp2+"/polls/MISSING_ID/votes", tok, ""); w5.Code != 404 {
		t.Fatalf("unknown poll got %d, want 404", w5.Code)
	}
}

func TestPollVotesLogShapeHidesIDs(t *testing.T) {
	if got := pathShape("/chats/120000000000000002@g.us/polls/3EB0POLLID/votes"); got != "/chats/<id>/polls/<id>/votes" {
		t.Fatalf("pathShape leaked id: %q", got)
	}
}

func TestPollVoteMonotonicOrderingPreventsResurrectingWithdrawal(t *testing.T) {
	st, _, _, _ := setup(t, false)
	pollID := "POLL_MONO_1"
	opts := []string{"Option A", "Option B"}
	if err := st.SavePoll(grp, pollID, "Approve?", opts, 1, 50); err != nil {
		t.Fatal(err)
	}

	// Exact sequence from Astra Blocker 5: vote A at ts=100 -> withdraw ([]) at ts=120 -> replay vote A at ts=110.
	if err := st.SavePollVote(grp, pollID, alice, "Alice", []string{"Option A"}, 100); err != nil {
		t.Fatalf("vote A at ts=100: %v", err)
	}
	if err := st.SavePollVote(grp, pollID, alice, "Alice", []string{}, 120); err != nil {
		t.Fatalf("withdraw at ts=120: %v", err)
	}
	if err := st.SavePollVote(grp, pollID, alice, "Alice", []string{"Option A"}, 110); err != nil {
		t.Fatalf("stale replay at ts=110 returned unexpected error: %v", err)
	}

	votes, tally := st.PollVotes(grp, pollID)
	if len(tally) != 0 || tally["Option A"] != 0 {
		t.Fatalf("stale replay resurrected tally: %+v", tally)
	}
	if len(votes) != 1 || len(votes[0].Selected) != 0 || votes[0].TS != 120 || votes[0].Rev != 2 {
		t.Fatalf("expected withdrawn vote at ts=120 rev=2, got %+v", votes)
	}

	// Legitimate newer re-vote at ts=130 succeeds and advances revision.
	if err := st.SavePollVote(grp, pollID, alice, "Alice", []string{"Option A"}, 130); err != nil {
		t.Fatalf("re-vote at ts=130: %v", err)
	}
	votes, tally = st.PollVotes(grp, pollID)
	if tally["Option A"] != 1 || len(votes) != 1 || votes[0].TS != 130 || votes[0].Rev != 3 {
		t.Fatalf("expected re-vote at ts=130 rev=3, got votes=%+v tally=%+v", votes, tally)
	}
}
