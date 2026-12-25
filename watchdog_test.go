package main

import (
	"bufio"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// SM-06, record and replay. testdata/soak-2026-12-08-stuck-connecting.csv is the shape of the 8 Dec 2026 incident in the
// gateway's own soak.csv format (numbers and states only): after a reboot the first connect failed, the state stayed
// `connecting` with loggedIn=false and connected=false, and nothing restarted it for 165 minutes because the watchdog
// only counted loggedIn && !connected. The test replays that timeline through the watchdog's own decision at its 30 s tick
// and a fake clock, so it needs no network, no sleep and no WhatsApp.

func readSoak(t *testing.T, path string) []SoakRow {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var rows []SoakRow
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		c := strings.Split(sc.Text(), ",")
		if c[0] == "ts" || len(c) < 7 {
			continue
		}
		ts, _ := strconv.ParseInt(c[0], 10, 64)
		rows = append(rows, SoakRow{TS: ts, Kind: c[1], State: c[4], LoggedIn: c[5] == "true", Connected: c[6] == "true"})
	}
	if len(rows) == 0 {
		t.Fatal("no rows in " + path)
	}
	return rows
}

// replay walks the rows at the watchdog's 30 s tick (each tick sees the newest row at or before it) and returns the
// second, counted from the first tick, at which the decision first says restart; -1 if it never does.
func replay(rows []SoakRow, decide func(LinkStatus, time.Time) bool) int {
	start, end := rows[0].TS, rows[len(rows)-1].TS
	i := 0
	for ts := start; ts <= end; ts += 30 {
		for i+1 < len(rows) && rows[i+1].TS <= ts {
			i++
		}
		r := rows[i]
		if decide(LinkStatus{State: r.State, LoggedIn: r.LoggedIn, Connected: r.Connected}, time.Unix(ts, 0)) {
			return int(ts - start)
		}
	}
	return -1
}

func TestWatchdogRecoversTheStuckConnectingTimelineOf8Dec(t *testing.T) {
	rows := readSoak(t, "testdata/soak-2026-12-08-stuck-connecting.csv")
	last := rows[len(rows)-1].TS - rows[0].TS
	if last < 160*60 {
		t.Fatalf("the replay must cover the 165 minute stall, covers %ds", last)
	}
	var d downWatch
	got := replay(rows, func(s LinkStatus, now time.Time) bool { return d.observe(s, now, 5*time.Minute) })
	// the first tick starts the clock; five minutes later the restart fires
	if got < 0 || got > 5*60+30 {
		t.Fatalf("recovery fired at %ds, want within 5 minutes (plus the first tick)", got)
	}
	// the same timeline under the old rule never fires: that is the 165 minute hang
	old := replay(rows, func(s LinkStatus, now time.Time) bool { return legacyWatch(s, now, 5*time.Minute) })
	if old != -1 {
		t.Fatalf("the old rule was meant to miss this timeline, fired at %ds", old)
	}
}

// legacyWatch is the rule before SM-06, kept here only as the oracle for the replay above.
var legacyDownSince time.Time

func legacyWatch(s LinkStatus, now time.Time, max time.Duration) bool {
	if s.LoggedIn && !s.Connected && s.State != "logged_out" && s.State != "banned" {
		if legacyDownSince.IsZero() {
			legacyDownSince = now
		} else if now.Sub(legacyDownSince) > max {
			return true
		}
	} else {
		legacyDownSince = time.Time{}
	}
	return false
}

func TestDownWatchRules(t *testing.T) {
	max := 5 * time.Minute
	t0 := time.Unix(1_800_000_000, 0)
	run := func(s LinkStatus, ticks int) (fired int) {
		var d downWatch
		for i := 0; i < ticks; i++ {
			if d.observe(s, t0.Add(time.Duration(i)*30*time.Second), max) {
				return i
			}
		}
		return -1
	}
	cases := []struct {
		name string
		s    LinkStatus
		want int // tick index it fires at, -1 never
	}{
		{"connecting, not logged in (the 8 Dec stall)", LinkStatus{State: "connecting"}, 10},
		{"logged in but disconnected (as before)", LinkStatus{State: "disconnected", LoggedIn: true}, 10},
		{"starting that never connects", LinkStatus{State: "starting"}, 10},
		{"connected", LinkStatus{State: "connected", LoggedIn: true, Connected: true}, -1},
		{"unlinked from the phone: only a person can fix it", LinkStatus{State: "logged_out", LoggedIn: true}, -1},
		{"banned", LinkStatus{State: "banned"}, -1},
		{"waiting for a QR scan", LinkStatus{State: "needs_qr"}, -1},
		{"pairing", LinkStatus{State: "pairing"}, -1},
		{"library outdated", LinkStatus{State: "outdated"}, -1},
	}
	for _, c := range cases {
		if got := run(c.s, 200); got != c.want {
			t.Errorf("%s: fired at tick %d, want %d", c.name, got, c.want)
		}
	}
}

func TestDownWatchClockResetsWhenTheLinkComesBackAndNeverLoopsTightly(t *testing.T) {
	max := 5 * time.Minute
	t0 := time.Unix(1_800_000_000, 0)
	var d downWatch
	down := LinkStatus{State: "connecting"}
	for i := 0; i < 9; i++ { // 4 minutes down
		if d.observe(down, t0.Add(time.Duration(i)*30*time.Second), max) {
			t.Fatalf("fired early at tick %d", i)
		}
	}
	if d.observe(LinkStatus{State: "connected", LoggedIn: true, Connected: true}, t0.Add(270*time.Second), max) {
		t.Fatal("a connected link restarted")
	}
	// down again: a fresh five minutes, not the old clock
	for i := 0; i < 10; i++ {
		if d.observe(down, t0.Add(300*time.Second+time.Duration(i)*30*time.Second), max) {
			t.Fatalf("restarted on the old clock at tick %d", i)
		}
	}
	if !d.observe(down, t0.Add(300*time.Second+10*30*time.Second), max) {
		t.Fatal("did not fire five minutes after the second drop")
	}
	// a state that needs a person (QR) clears the clock, so a gateway waiting for a scan never restarts
	d = downWatch{}
	for i := 0; i < 100; i++ {
		if d.observe(LinkStatus{State: "needs_qr"}, t0.Add(time.Duration(i)*30*time.Second), max) {
			t.Fatal("restarted while waiting for a QR scan")
		}
	}
}
