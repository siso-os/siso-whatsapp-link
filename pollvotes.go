package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types/events"
)

const defaultPollExpiry = 24 * time.Hour

var (
	ErrPollNotFound       = errors.New("poll not found")
	ErrPollExpired        = errors.New("poll expired")
	ErrPollInvalidOption  = errors.New("invalid poll option")
	ErrPollTooManyOptions = errors.New("too many poll options selected")
)

const pollSchema = `
CREATE TABLE IF NOT EXISTS polls (
  chat TEXT NOT NULL,
  id TEXT NOT NULL,
  question_enc BLOB,
  options_enc BLOB,
  selectable INTEGER NOT NULL DEFAULT 1,
  created_at INTEGER NOT NULL,
  PRIMARY KEY (chat, id)
);
CREATE TABLE IF NOT EXISTS poll_votes (
  chat TEXT NOT NULL,
  poll_id TEXT NOT NULL,
  voter TEXT NOT NULL,
  voter_name TEXT NOT NULL DEFAULT '',
  selected_enc BLOB,
  ts INTEGER NOT NULL,
  ts_ms INTEGER NOT NULL DEFAULT 0,
  event_id TEXT NOT NULL DEFAULT '',
  rev INTEGER NOT NULL DEFAULT 1,
  PRIMARY KEY (chat, poll_id, voter)
);
CREATE INDEX IF NOT EXISTS poll_votes_lookup ON poll_votes(chat, poll_id);
`

type PollRecord struct {
	Chat       string   `json:"chat"`
	ID         string   `json:"id"`
	Question   string   `json:"question"`
	Options    []string `json:"options"`
	Selectable int      `json:"selectable"`
	CreatedAt  int64    `json:"createdAt"`
}

type PollVoteRecord struct {
	Voter     string   `json:"voter"`
	VoterName string   `json:"voterName,omitempty"`
	Selected  []string `json:"selected"`
	TS        int64    `json:"ts"`
	TSMs      int64    `json:"tsMs,omitempty"`
	EventID   string   `json:"eventId,omitempty"`
	Rev       int64    `json:"rev,omitempty"`
}

type PollSummary struct {
	PollRecord
	Votes []PollVoteRecord `json:"votes"`
	Tally map[string]int   `json:"tally"`
}

func (s *Store) initPollSchema() error {
	if _, err := s.db.Exec(pollSchema); err != nil {
		return err
	}
	migrations := []struct{ col, def string }{
		{"ts_ms", "INTEGER NOT NULL DEFAULT 0"},
		{"event_id", "TEXT NOT NULL DEFAULT ''"},
		{"rev", "INTEGER NOT NULL DEFAULT 1"},
	}
	for _, m := range migrations {
		if err := ensureColumn(s.db, "poll_votes", m.col, m.def); err != nil {
			return err
		}
	}
	return nil
}

func hashPollOption(opt string) string {
	sum := sha256.Sum256([]byte(opt))
	return hex.EncodeToString(sum[:])
}

func (s *Store) pollExpiryDuration() time.Duration {
	if s.pollExpiry > 0 {
		return s.pollExpiry
	}
	return defaultPollExpiry
}

func (s *Store) nowUnix() int64 {
	if s.now != nil {
		return s.now().Unix()
	}
	return time.Now().Unix()
}

func (l *Link) nowUnix() int64 {
	if l != nil && l.now != nil {
		return l.now().Unix()
	}
	return time.Now().Unix()
}

func pollMaxSelectable(selectable, optionCount int) int {
	if selectable > 0 {
		return selectable
	}
	return optionCount
}

func resolvePollOptions(options []string, selectable int, selectedHashes [][]byte) ([]string, error) {
	if len(selectedHashes) == 0 {
		return []string{}, nil // explicit unvote
	}
	byHash := make(map[string]string, len(options))
	for _, opt := range options {
		byHash[hashPollOption(opt)] = opt
	}
	out := make([]string, 0, len(selectedHashes))
	seen := make(map[string]bool, len(selectedHashes))
	for _, raw := range selectedHashes {
		h := hex.EncodeToString(raw)
		name, ok := byHash[h]
		if !ok {
			return nil, ErrPollInvalidOption
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	if len(out) > pollMaxSelectable(selectable, len(options)) {
		return nil, ErrPollTooManyOptions
	}
	return out, nil
}

func validatePollSelection(options []string, selectable int, selected []string) ([]string, error) {
	if len(selected) == 0 {
		return []string{}, nil // explicit unvote
	}
	allowed := make(map[string]bool, len(options))
	for _, opt := range options {
		allowed[opt] = true
	}
	clean := make([]string, 0, len(selected))
	seen := make(map[string]bool, len(selected))
	for _, opt := range selected {
		if !allowed[opt] {
			return nil, ErrPollInvalidOption
		}
		if !seen[opt] {
			seen[opt] = true
			clean = append(clean, opt)
		}
	}
	if len(clean) > pollMaxSelectable(selectable, len(options)) {
		return nil, ErrPollTooManyOptions
	}
	return clean, nil
}

func (s *Store) SavePoll(chat, id, question string, options []string, selectable int, createdAt int64) error {
	if chat == "" || id == "" {
		return nil
	}
	optJSON, err := json.Marshal(options)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// (chat, id) is immutable once created: created_at and poll options are never reset or overwritten on replay.
	_, err = s.db.Exec(
		`INSERT INTO polls (chat, id, question_enc, options_enc, selectable, created_at) VALUES (?,?,?,?,?,?)
		 ON CONFLICT(chat, id) DO NOTHING`,
		chat, id, s.seal([]byte(question)), s.seal(optJSON), selectable, createdAt,
	)
	return err
}

func (s *Store) getPollLocked(chat, id string) (PollRecord, bool) {
	var p PollRecord
	var qEnc, oEnc []byte
	err := s.db.QueryRow(
		`SELECT chat, id, question_enc, options_enc, selectable, created_at FROM polls WHERE chat=? AND id=?`,
		chat, id,
	).Scan(&p.Chat, &p.ID, &qEnc, &oEnc, &p.Selectable, &p.CreatedAt)
	if err != nil {
		return PollRecord{}, false
	}
	if b := s.open(qEnc); b != nil {
		p.Question = string(b)
	}
	if b := s.open(oEnc); b != nil {
		_ = json.Unmarshal(b, &p.Options)
	}
	if p.Options == nil {
		p.Options = []string{}
	}
	return p, true
}

func (s *Store) GetPoll(chat, id string) (PollRecord, bool) {
	return s.getPollLocked(chat, id)
}

func (s *Store) ListPolls(chat string, limit int) []PollRecord {
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	rows, err := s.db.Query(
		`SELECT chat, id, question_enc, options_enc, selectable, created_at FROM polls WHERE chat=? ORDER BY created_at DESC LIMIT ?`,
		chat, limit,
	)
	if err != nil {
		return []PollRecord{}
	}
	defer rows.Close()
	out := make([]PollRecord, 0)
	for rows.Next() {
		var p PollRecord
		var qEnc, oEnc []byte
		if err := rows.Scan(&p.Chat, &p.ID, &qEnc, &oEnc, &p.Selectable, &p.CreatedAt); err != nil {
			continue
		}
		if b := s.open(qEnc); b != nil {
			p.Question = string(b)
		}
		if b := s.open(oEnc); b != nil {
			_ = json.Unmarshal(b, &p.Options)
		}
		if p.Options == nil {
			p.Options = []string{}
		}
		out = append(out, p)
	}
	return out
}

func sameSelection(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	set := make(map[string]struct{}, len(a))
	for _, opt := range a {
		set[opt] = struct{}{}
	}
	for _, opt := range b {
		if _, ok := set[opt]; !ok {
			return false
		}
	}
	return true
}

func shouldApplyPollVote(exTS, exTSMs int64, exEventID string, exSel []string, inTS, inTSMs int64, inEventID string, inSel []string) bool {
	if inTS < exTS {
		return false
	}
	if inTS > exTS {
		return true
	}
	if inTSMs > 0 && exTSMs > 0 {
		if inTSMs < exTSMs {
			return false
		}
		if inTSMs > exTSMs {
			return true
		}
	}
	if sameSelection(exSel, inSel) {
		return false
	}
	// Conservative tie handling: never resurrect an active vote over an empty withdrawal on an exact tie;
	// conversely, an explicit withdrawal wins a same-timestamp tie over an active selection.
	if len(exSel) == 0 && len(inSel) > 0 {
		return false
	}
	if len(exSel) > 0 && len(inSel) == 0 {
		return true
	}
	return inEventID != "" && exEventID != "" && inEventID > exEventID
}

func (s *Store) SavePollVote(chat, pollID, voter, voterName string, selected []string, ts int64) error {
	_, err := s.SavePollVoteMeta(chat, pollID, voter, voterName, selected, ts, 0, "")
	return err
}

func (s *Store) SavePollVoteMeta(chat, pollID, voter, voterName string, selected []string, ts, tsMs int64, eventID string) (bool, error) {
	if chat == "" || pollID == "" || voter == "" {
		return false, ErrPollNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	poll, ok := s.getPollLocked(chat, pollID)
	if !ok {
		return false, ErrPollNotFound
	}
	if ts <= 0 {
		ts = s.nowUnix()
	}
	if tsMs < 0 {
		tsMs = 0
	}
	if poll.CreatedAt > 0 {
		deadline := poll.CreatedAt + int64(s.pollExpiryDuration().Seconds())
		if ts > deadline || (s.now != nil && s.now().Unix() > deadline) {
			return false, ErrPollExpired
		}
	}
	clean, err := validatePollSelection(poll.Options, poll.Selectable, selected)
	if err != nil {
		return false, err
	}
	selJSON, err := json.Marshal(clean)
	if err != nil {
		return false, err
	}
	var exVoterName, exEventID string
	var exSelEnc []byte
	var exTS, exTSMs, exRev int64
	err = s.db.QueryRow(
		`SELECT voter_name, selected_enc, ts, ts_ms, event_id, rev FROM poll_votes WHERE chat=? AND poll_id=? AND voter=?`,
		chat, pollID, voter,
	).Scan(&exVoterName, &exSelEnc, &exTS, &exTSMs, &exEventID, &exRev)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if err == nil {
		var exSelected []string
		if b := s.open(exSelEnc); b != nil {
			_ = json.Unmarshal(b, &exSelected)
		}
		if !shouldApplyPollVote(exTS, exTSMs, exEventID, exSelected, ts, tsMs, eventID, clean) {
			return false, nil
		}
		if voterName == "" {
			voterName = exVoterName
		}
		nextRev := exRev + 1
		if nextRev < 2 {
			nextRev = 2
		}
		_, err = s.db.Exec(
			`UPDATE poll_votes SET voter_name=?, selected_enc=?, ts=?, ts_ms=?, event_id=?, rev=? WHERE chat=? AND poll_id=? AND voter=?`,
			voterName, s.seal(selJSON), ts, tsMs, eventID, nextRev, chat, pollID, voter,
		)
		return err == nil, err
	}
	_, err = s.db.Exec(
		`INSERT INTO poll_votes (chat, poll_id, voter, voter_name, selected_enc, ts, ts_ms, event_id, rev) VALUES (?,?,?,?,?,?,?,?,1)`,
		chat, pollID, voter, voterName, s.seal(selJSON), ts, tsMs, eventID,
	)
	return err == nil, err
}

func (s *Store) PollVotes(chat, pollID string) ([]PollVoteRecord, map[string]int) {
	rows, err := s.db.Query(
		`SELECT voter, voter_name, selected_enc, ts, ts_ms, event_id, rev FROM poll_votes WHERE chat=? AND poll_id=? ORDER BY ts ASC`,
		chat, pollID,
	)
	if err != nil {
		return []PollVoteRecord{}, map[string]int{}
	}
	defer rows.Close()
	votes := make([]PollVoteRecord, 0)
	tally := make(map[string]int)
	for rows.Next() {
		var v PollVoteRecord
		var selEnc []byte
		if err := rows.Scan(&v.Voter, &v.VoterName, &selEnc, &v.TS, &v.TSMs, &v.EventID, &v.Rev); err != nil {
			continue
		}
		if b := s.open(selEnc); b != nil {
			_ = json.Unmarshal(b, &v.Selected)
		}
		if v.Selected == nil {
			v.Selected = []string{}
		}
		for _, opt := range v.Selected {
			tally[opt]++
		}
		votes = append(votes, v)
	}
	return votes, tally
}

func extractPollCreation(m *waE2E.Message) (question string, options []string, selectable int, ok bool) {
	if m == nil {
		return "", nil, 0, false
	}
	pc := m.GetPollCreationMessage()
	if pc == nil {
		pc = m.GetPollCreationMessageV2()
	}
	if pc == nil {
		pc = m.GetPollCreationMessageV3()
	}
	if pc == nil {
		return "", nil, 0, false
	}
	opts := make([]string, 0, len(pc.GetOptions()))
	for _, o := range pc.GetOptions() {
		if name := o.GetOptionName(); name != "" {
			opts = append(opts, name)
		}
	}
	return pc.GetName(), opts, int(pc.GetSelectableOptionsCount()), true
}

func (l *Link) applyPollVote(chat, pollID, voter, voterName string, fromMe bool, selectedHashes [][]byte, ts int64, live bool) error {
	return l.applyPollVoteMeta(chat, pollID, voter, voterName, fromMe, selectedHashes, ts, 0, "", live)
}

func (l *Link) applyPollVoteMeta(chat, pollID, voter, voterName string, fromMe bool, selectedHashes [][]byte, ts, tsMs int64, eventID string, live bool) error {
	poll, ok := l.st.GetPoll(chat, pollID)
	if !ok {
		return ErrPollNotFound
	}
	now := l.nowUnix()
	if ts <= 0 {
		ts = now
	}
	if poll.CreatedAt > 0 {
		deadline := poll.CreatedAt + int64(l.st.pollExpiryDuration().Seconds())
		if ts > deadline || now > deadline {
			return ErrPollExpired
		}
	}
	selected, err := resolvePollOptions(poll.Options, poll.Selectable, selectedHashes)
	if err != nil {
		return err
	}
	applied, err := l.st.SavePollVoteMeta(chat, pollID, voter, voterName, selected, ts, tsMs, eventID)
	if err != nil {
		return err
	}
	if !applied {
		return nil
	}
	if !fromMe {
		l.st.NoteReaction(chat, ts)
	}
	if live && l.hub != nil {
		l.hub.Publish(Event{Type: "poll_vote", Chat: chat, PollID: pollID})
	}
	return nil
}

func (l *Link) recordPollVote(ctx context.Context, chat string, e *events.Message, live bool) {
	pu := e.Message.GetPollUpdateMessage()
	if pu == nil {
		return
	}
	pollID := pu.GetPollCreationMessageKey().GetID()
	if pollID == "" {
		return
	}
	if _, ok := l.st.GetPoll(chat, pollID); !ok {
		log.Printf("poll-vote: rejected (%v)", ErrPollNotFound)
		return
	}
	pv, err := l.cli.DecryptPollVote(ctx, e)
	if err != nil {
		log.Printf("poll-vote: decrypt failed: %v", err)
		return
	}
	voter := l.canon(ctx, e.Info.Sender)
	if e.Info.IsFromMe && l.cli != nil && l.cli.Store != nil && l.cli.Store.ID != nil {
		voter = l.cli.Store.ID.ToNonAD().String()
	}
	ts := e.Info.Timestamp.Unix()
	tsMs := pu.GetSenderTimestampMS()
	if ts <= 0 && tsMs > 0 {
		ts = tsMs / 1000
	}
	if err := l.applyPollVoteMeta(chat, pollID, voter, e.Info.PushName, e.Info.IsFromMe, pv.GetSelectedOptions(), ts, tsMs, e.Info.ID, live); err != nil {
		log.Printf("poll-vote: rejected (%v)", err)
	}
}

func (a *API) chatPolls(w http.ResponseWriter, r *http.Request) {
	chat := jidParam(r)
	if chat == "" {
		writeJSON(w, 400, map[string]string{"error": "chat required"})
		return
	}
	limit := 20
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	polls := a.st.ListPolls(chat, limit)
	out := make([]PollSummary, 0, len(polls))
	for _, p := range polls {
		votes, tally := a.st.PollVotes(chat, p.ID)
		out = append(out, PollSummary{PollRecord: p, Votes: votes, Tally: tally})
	}
	writeJSON(w, 200, map[string]any{"polls": out})
}

func (a *API) pollVotes(w http.ResponseWriter, r *http.Request) {
	chat := jidParam(r)
	pollID := r.PathValue("id")
	if chat == "" || pollID == "" {
		writeJSON(w, 400, map[string]string{"error": "chat and poll id required"})
		return
	}
	poll, found := a.st.GetPoll(chat, pollID)
	if !found {
		writeJSON(w, 404, map[string]string{"error": "poll not found"})
		return
	}
	votes, tally := a.st.PollVotes(chat, pollID)
	writeJSON(w, 200, map[string]any{
		"poll":  poll,
		"votes": votes,
		"tally": tally,
	})
}
