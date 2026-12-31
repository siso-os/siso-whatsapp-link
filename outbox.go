package main

// The sealed quiet-hours outbox (0.6). A proactive message that arrives in its chat's quiet window is never dropped and
// never sent at 02:36: the gateway answers 202 {qid, notBefore} and keeps the words here, sealed with the same AES-GCM key
// as message text, until the window ends. Then a drainer sends them through the same breaker and pace as a live send.
// The words are zeroed the moment the message is sent. Nothing leaves the table unsent except (shown in /health) a row
// that expired after 72 h or failed five times; a paused chat or a tripped breaker only holds a row, it never drops one.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"time"
)

const (
	outboxTick      = 30 * time.Second
	outboxExpireAge = 72 * time.Hour
	outboxMaxTries  = 5
)

// outBody is what the outbox keeps of a message: the bare words (the label is applied when it is sent, so the chat's
// "first post" intro is decided then), or an image with its caption, and the message it quotes.
type outBody struct {
	Text     string   `json:"text,omitempty"`
	Image    string   `json:"image,omitempty"` // base64
	Caption  string   `json:"caption,omitempty"`
	ReplyTo  string   `json:"replyTo,omitempty"`
	Mentions []string `json:"mentions,omitempty"`
	Voice    string   `json:"voice,omitempty"` // "bot" when it wears the chat's bot label (0.7); absent: the assistant's
}

type outRow struct {
	QID, Chat, Key, Kind, FP string
	Created, NotBefore       int64
	Tries                    int
	Body                     outBody
}

func newQID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return "q" + hex.EncodeToString(b)
}

// OutboxPut queues one message. dup: the (chat, key) is already queued or sent, and id names it.
func (s *Store) OutboxPut(chat, key, kind, fp string, body outBody, created, notBefore time.Time) (qid string, dup bool, err error) {
	raw, _ := json.Marshal(body)
	s.mu.Lock()
	defer s.mu.Unlock()
	qid = newQID()
	_, err = s.db.Exec(`INSERT INTO outbox (qid,chat,key,kind,body_enc,fp,created,not_before) VALUES (?,?,?,?,?,?,?,?)`,
		qid, chat, key, kind, s.seal(raw), fp, created.Unix(), notBefore.Unix())
	if err != nil {
		var existing string
		if s.db.QueryRow(`SELECT qid FROM outbox WHERE chat=? AND key=? AND state IN ('queued','sent')`, chat, key).Scan(&existing) == nil {
			return existing, true, nil
		}
		return "", false, err
	}
	return qid, false, nil
}

// OutboxDue is the queued rows whose time has come, oldest first.
func (s *Store) OutboxDue(now time.Time, limit int) []outRow {
	rows, err := s.db.Query(`SELECT qid,chat,key,kind,fp,created,not_before,tries,body_enc FROM outbox
WHERE state='queued' AND not_before<=? ORDER BY not_before, created LIMIT ?`, now.Unix(), limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []outRow
	for rows.Next() {
		var r outRow
		var enc []byte
		if rows.Scan(&r.QID, &r.Chat, &r.Key, &r.Kind, &r.FP, &r.Created, &r.NotBefore, &r.Tries, &enc) == nil {
			json.Unmarshal(s.open(enc), &r.Body)
			out = append(out, r)
		}
	}
	return out
}

func (s *Store) outboxSet(qid, query string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.db.Exec(query+` WHERE qid=?`, append(args, qid)...)
}

func (s *Store) outboxSetQueued(qid, query string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.db.Exec(query+` WHERE qid=? AND state='queued'`, append(args, qid)...)
}

func (s *Store) OutboxHold(qid string, notBefore time.Time, why string) {
	s.outboxSetQueued(qid, `UPDATE outbox SET not_before=?, why=?`, notBefore.Unix(), why)
}

func (s *Store) OutboxSent(qid, id string) {
	s.outboxSet(qid, `UPDATE outbox SET state='sent', sent_id=?, body_enc=NULL, why=''`, id)
}

func (s *Store) OutboxFail(qid, state, why string) {
	s.outboxSetQueued(qid, `UPDATE outbox SET state=?, why=?, body_enc=NULL`, state, why)
}

func (s *Store) OutboxTry(qid string, notBefore time.Time, why string) int {
	s.outboxSetQueued(qid, `UPDATE outbox SET tries=tries+1, not_before=?, why=?`, notBefore.Unix(), why)
	var n int
	s.db.QueryRow(`SELECT tries FROM outbox WHERE qid=?`, qid).Scan(&n)
	return n
}

// OutboxIsQueued reports whether qid is still in the cancellable 'queued' state.
func (s *Store) OutboxIsQueued(qid string) bool {
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE qid=? AND state='queued'`, qid).Scan(&n)
	return n == 1
}

// OutboxCancel transitions a queued outbox item to terminal state 'cancelled', zeroing its sealed words while
// preserving the audit row. Returns (state, cancelled, found, err).
func (s *Store) OutboxCancel(qid string) (state string, cancelled, found bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE outbox SET state='cancelled', why='cancelled by owner', body_enc=NULL WHERE qid=? AND state='queued'`, qid)
	if err != nil {
		return "", false, false, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return "cancelled", true, true, nil
	}
	err = s.db.QueryRow(`SELECT state FROM outbox WHERE qid=?`, qid).Scan(&state)
	if err == sql.ErrNoRows {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, err
	}
	return state, false, true, nil
}

// OutboxStats: counts and ages only, never words or chat ids.
type OutboxStats struct {
	Queued      int   `json:"queued"`
	Held        int   `json:"held"` // queued rows past their time: held by a pause, a breaker or a down link
	Failed      int   `json:"failed"`
	Expired     int   `json:"expired"`
	Cancelled   int   `json:"cancelled"`
	OldestAgeSe int64 `json:"oldestAgeSec"`
}

func (s *Store) OutboxStats(now time.Time) (o OutboxStats) {
	s.db.QueryRow(`SELECT COALESCE(SUM(state='queued'),0), COALESCE(SUM(state='queued' AND not_before<=?),0),
COALESCE(SUM(state='failed'),0), COALESCE(SUM(state='expired'),0), COALESCE(SUM(state='cancelled'),0),
COALESCE(MIN(CASE WHEN state='queued' THEN created END),0) FROM outbox`, now.Unix()).
		Scan(&o.Queued, &o.Held, &o.Failed, &o.Expired, &o.Cancelled, &o.OldestAgeSe)
	if o.OldestAgeSe > 0 {
		o.OldestAgeSe = now.Unix() - o.OldestAgeSe
	}
	return
}

// RunOutbox drains the outbox every outboxTick until ctx ends.
func (a *API) RunOutbox(ctx context.Context) {
	t := time.NewTicker(outboxTick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.DrainOutbox(ctx, a.clock())
		}
	}
}

// DrainOutbox sends what is due at now (up to 5 rows) and returns how many went out.
func (a *API) DrainOutbox(ctx context.Context, now time.Time) (sent int) {
	for _, r := range a.st.OutboxDue(now, 5) {
		pol := a.policy.For(r.Chat)
		switch {
		case a.st.Paused(r.Chat):
			a.st.OutboxHold(r.QID, now.Add(pauseHoldFor), "paused")
			continue
		case time.Unix(r.Created, 0).Before(now.Add(-outboxExpireAge)):
			a.st.OutboxFail(r.QID, "expired", "72h")
			continue
		}
		if until, ok := quietUntil(now, pol.Location(), pol.Quiet); ok { // the policy changed since it was queued
			a.st.OutboxHold(r.QID, until, "quiet")
			continue
		}
		if !a.link.Status().Connected {
			a.st.OutboxHold(r.QID, now.Add(linkDownRetry), "link down")
			continue
		}
		in := dispatchIn{Chat: r.Chat, Key: r.Key, Kind: Kind(r.Kind), Agent: true, Voice: Voice(r.Body.Voice), Mentions: r.Body.Mentions, Now: now, ReplyTo: r.Body.ReplyTo}
		if r.Body.Image != "" {
			raw, err := base64.StdEncoding.DecodeString(r.Body.Image)
			if err == nil {
				var img OutImage
				if img, err = checkImage(raw); err == nil {
					in.Img, in.Bare = &img, r.Body.Caption
				}
			}
			if err != nil {
				a.st.OutboxFail(r.QID, "failed", "image")
				continue
			}
		} else {
			in.Bare = r.Body.Text
		}
		if r.Body.ReplyTo != "" {
			q, ok := a.st.QuoteOf(r.Chat, r.Body.ReplyTo)
			if !ok {
				in.ReplyTo = ""
			} else {
				in.Reply = &q
			}
		}
		if !a.st.OutboxIsQueued(r.QID) {
			continue
		}
		res := a.dispatch(ctx, in)
		switch {
		case res.Code == 200 && res.ID != "":
			a.st.OutboxSent(r.QID, res.ID)
			sent++
		case res.Code == 409:
			a.st.OutboxFail(r.QID, "expired", "duplicate of an earlier send")
		case res.Code == 429 && res.Retry > 0:
			a.st.OutboxHold(r.QID, now.Add(res.Retry), "held: pace")
		case res.Code == 429:
			a.st.OutboxHold(r.QID, now.Add(pauseHoldFor), "held: the client has not answered")
		case res.Code == 503:
			a.st.OutboxHold(r.QID, now.Add(linkDownRetry), "link down")
		default:
			if n := a.st.OutboxTry(r.QID, now.Add(time.Minute), res.Err); n >= outboxMaxTries {
				a.st.OutboxFail(r.QID, "failed", res.Err)
			}
		}
	}
	return sent
}
