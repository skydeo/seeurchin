package poll_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/enderu/seeurchin/internal/poll"
	"github.com/enderu/seeurchin/internal/store"
)

// fakeResolver returns a movie for any item id, so nominations validate without
// a real Jellyfin.
type fakeResolver struct{}

func (fakeResolver) GetItem(_ context.Context, id string) (*poll.ResolvedItem, error) {
	return &poll.ResolvedItem{ID: id, Title: "Title " + id, Type: "Movie", Year: 2020}, nil
}

func newSvc(t *testing.T) (*poll.Service, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return poll.NewService(st, fakeResolver{}, 0), st
}

func baseInput() poll.CreatePollInput {
	return poll.CreatePollInput{
		Title:        "Movie Night",
		HostName:     "Alice",
		LibraryScope: poll.ScopeBoth,
		VotingMethod: "approval",
		AllowGuests:  true,
	}
}

func nominate(t *testing.T, svc *poll.Service, p *poll.Poll, by *poll.Participant, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := svc.SubmitNomination(context.Background(), p, by, id); err != nil {
			t.Fatalf("nominate %q: %v", id, err)
		}
	}
}

// near asserts that a duration in seconds is within tol of want.
func near(t *testing.T, label string, gotSec, want, tol int) {
	t.Helper()
	if gotSec < want-tol || gotSec > want+tol {
		t.Fatalf("%s = %ds, want ~%ds", label, gotSec, want)
	}
}

func TestQuickTimerLifecycle(t *testing.T) {
	svc, st := newSvc(t)
	ctx := context.Background()
	in := baseInput()
	in.DeadlineMode = poll.DeadlineQuick
	in.Round1DurationSec = 60
	in.Round2DurationSec = 30

	p, host, err := svc.CreatePoll(ctx, in)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if p.DeadlineMode != poll.DeadlineQuick || p.Round1DurationSec != 60 {
		t.Fatalf("config not stored: %+v", p)
	}
	if p.Round1ClosesAt != nil {
		t.Fatal("round 1 should be armed (ClosesAt nil) until the host starts it")
	}

	// Start → running.
	if _, err := svc.StartTimer(ctx, p, host); err != nil {
		t.Fatalf("start: %v", err)
	}
	got, _ := st.GetPollByID(ctx, p.ID)
	if got.Round1ClosesAt == nil {
		t.Fatal("start should stamp round1_closes_at")
	}
	near(t, "remaining after start", int(time.Until(*got.Round1ClosesAt).Seconds()), 60, 3)

	// Pause → remembers remaining, clears ClosesAt.
	if _, err := svc.PauseTimer(ctx, got, host); err != nil {
		t.Fatalf("pause: %v", err)
	}
	got, _ = st.GetPollByID(ctx, p.ID)
	if got.Round1ClosesAt != nil {
		t.Fatal("pause should clear round1_closes_at")
	}
	near(t, "paused remaining", got.TimerPausedSec, 60, 3)

	// Extend while paused.
	if _, err := svc.ExtendTimer(ctx, got, host, 30); err != nil {
		t.Fatalf("extend: %v", err)
	}
	got, _ = st.GetPollByID(ctx, p.ID)
	near(t, "paused remaining after +30", got.TimerPausedSec, 90, 3)

	// Resume → re-stamps from remaining.
	if _, err := svc.StartTimer(ctx, got, host); err != nil {
		t.Fatalf("resume: %v", err)
	}
	got, _ = st.GetPollByID(ctx, p.ID)
	if got.TimerPausedSec != 0 || got.Round1ClosesAt == nil {
		t.Fatalf("resume should clear paused + restamp: %+v", got)
	}
	near(t, "remaining after resume", int(time.Until(*got.Round1ClosesAt).Seconds()), 90, 3)
}

func TestSweepAdvancesQuickRound1ToRound2(t *testing.T) {
	svc, st := newSvc(t)
	ctx := context.Background()
	in := baseInput()
	in.DeadlineMode = poll.DeadlineQuick
	in.Round1DurationSec = 10
	in.Round2DurationSec = 20

	p, host, err := svc.CreatePoll(ctx, in)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	nominate(t, svc, p, host, "a", "b")
	if _, err := svc.StartTimer(ctx, p, host); err != nil {
		t.Fatalf("start: %v", err)
	}

	changed, err := svc.SweepDueTimers(ctx, time.Now().Add(11*time.Second))
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(changed) != 1 {
		t.Fatalf("expected 1 changed poll, got %d", len(changed))
	}
	got, _ := st.GetPollByID(ctx, p.ID)
	if got.Status != poll.StatusRound2 {
		t.Fatalf("status = %q, want round2", got.Status)
	}
	if got.Round2ClosesAt == nil {
		t.Fatal("entering round 2 should stamp round2_closes_at (quick)")
	}
	if got.TimerPausedSec != 0 {
		t.Fatalf("paused should reset on advance, got %d", got.TimerPausedSec)
	}
}

func TestSweepLoneNomineeWins(t *testing.T) {
	svc, st := newSvc(t)
	ctx := context.Background()
	in := baseInput()
	in.DeadlineMode = poll.DeadlineQuick
	in.Round1DurationSec = 10

	p, host, err := svc.CreatePoll(ctx, in)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	nominate(t, svc, p, host, "solo")
	if _, err := svc.StartTimer(ctx, p, host); err != nil {
		t.Fatalf("start: %v", err)
	}

	if _, err := svc.SweepDueTimers(ctx, time.Now().Add(11*time.Second)); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	got, _ := st.GetPollByID(ctx, p.ID)
	if got.Status != poll.StatusClosed {
		t.Fatalf("status = %q, want closed", got.Status)
	}
	noms, _ := st.ListNominations(ctx, p.ID)
	if len(noms) != 1 || got.WinnerNominationID != noms[0].ID {
		t.Fatalf("lone nominee not crowned: winner=%q noms=%d", got.WinnerNominationID, len(noms))
	}
}

func TestSweepZeroNominationsClosesEmpty(t *testing.T) {
	svc, st := newSvc(t)
	ctx := context.Background()
	in := baseInput()
	in.DeadlineMode = poll.DeadlineQuick
	in.Round1DurationSec = 10

	p, host, err := svc.CreatePoll(ctx, in)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := svc.StartTimer(ctx, p, host); err != nil {
		t.Fatalf("start: %v", err)
	}

	if _, err := svc.SweepDueTimers(ctx, time.Now().Add(11*time.Second)); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	got, _ := st.GetPollByID(ctx, p.ID)
	if got.Status != poll.StatusClosed {
		t.Fatalf("status = %q, want closed", got.Status)
	}
	if got.WinnerNominationID != "" {
		t.Fatalf("empty poll should have no winner, got %q", got.WinnerNominationID)
	}
}

func TestScheduledValidation(t *testing.T) {
	svc, _ := newSvc(t)
	ctx := context.Background()
	now := time.Now()

	past := now.Add(-time.Hour)
	in := baseInput()
	in.DeadlineMode = poll.DeadlineScheduled
	in.Round1ClosesAt = &past
	if _, _, err := svc.CreatePoll(ctx, in); err == nil {
		t.Fatal("expected error for past close time")
	}

	r1 := now.Add(2 * time.Hour)
	r2 := now.Add(time.Hour) // before r1 — invalid
	in = baseInput()
	in.DeadlineMode = poll.DeadlineScheduled
	in.Round1ClosesAt = &r1
	in.Round2ClosesAt = &r2
	if _, _, err := svc.CreatePoll(ctx, in); err == nil {
		t.Fatal("expected error when nominations close after voting")
	}

	r1 = now.Add(time.Hour)
	r2 = now.Add(2 * time.Hour)
	in = baseInput()
	in.DeadlineMode = poll.DeadlineScheduled
	in.Round1ClosesAt = &r1
	in.Round2ClosesAt = &r2
	p, _, err := svc.CreatePoll(ctx, in)
	if err != nil {
		t.Fatalf("valid scheduled poll rejected: %v", err)
	}
	if p.Round1ClosesAt == nil || p.Round2ClosesAt == nil {
		t.Fatal("scheduled close times not stored")
	}
}

func TestQuickRequiresADuration(t *testing.T) {
	svc, _ := newSvc(t)
	in := baseInput()
	in.DeadlineMode = poll.DeadlineQuick // no durations
	if _, _, err := svc.CreatePoll(context.Background(), in); err == nil {
		t.Fatal("quick mode with no durations should error")
	}
}

func TestOnlyHostControlsTimer(t *testing.T) {
	svc, _ := newSvc(t)
	ctx := context.Background()
	in := baseInput()
	in.DeadlineMode = poll.DeadlineQuick
	in.Round1DurationSec = 30

	p, _, err := svc.CreatePoll(ctx, in)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	guest, err := svc.Join(ctx, p, "Bob", "")
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if _, err := svc.StartTimer(ctx, p, guest); err == nil {
		t.Fatal("a guest should not be able to start the timer")
	}
}

func TestManualAdvanceUntimedStillNeedsTwo(t *testing.T) {
	svc, _ := newSvc(t)
	ctx := context.Background()
	p, host, err := svc.CreatePoll(ctx, baseInput()) // DeadlineNone
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	nominate(t, svc, p, host, "only-one")
	if _, err := svc.Advance(ctx, p, host); err == nil {
		t.Fatal("untimed poll should still require 2 nominations to advance manually")
	}
}

func TestEndNowOnTimedPollCrownsLoneNominee(t *testing.T) {
	svc, st := newSvc(t)
	ctx := context.Background()
	in := baseInput()
	in.DeadlineMode = poll.DeadlineQuick
	in.Round1DurationSec = 60

	p, host, err := svc.CreatePoll(ctx, in)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	nominate(t, svc, p, host, "solo")
	if _, err := svc.StartTimer(ctx, p, host); err != nil {
		t.Fatalf("start: %v", err)
	}
	// "End now" is a host-driven Advance; on a timed poll it resolves gracefully.
	if _, err := svc.Advance(ctx, p, host); err != nil {
		t.Fatalf("advance: %v", err)
	}
	got, _ := st.GetPollByID(ctx, p.ID)
	if got.Status != poll.StatusClosed || got.WinnerNominationID == "" {
		t.Fatalf("end-now should crown the lone nominee: %+v", got)
	}
}

// tiedClosedPoll builds a closed approval poll where host and guest each
// approve a different title, so the tally is a two-way tie.
func tiedClosedPoll(t *testing.T) (*poll.Service, *poll.Poll, *poll.Participant, *poll.Participant) {
	t.Helper()
	svc, st := newSvc(t)
	ctx := context.Background()
	p, host, err := svc.CreatePoll(ctx, baseInput())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	guest, err := svc.Join(ctx, p, "Bob", "")
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	nominate(t, svc, p, host, "a", "b")
	if p, err = svc.Advance(ctx, p, host); err != nil {
		t.Fatalf("advance to round 2: %v", err)
	}
	noms, _ := st.ListNominations(ctx, p.ID)
	if err := svc.CastVotes(ctx, p, host, map[string]int{noms[0].ID: 1}); err != nil {
		t.Fatalf("host vote: %v", err)
	}
	if err := svc.CastVotes(ctx, p, guest, map[string]int{noms[1].ID: 1}); err != nil {
		t.Fatalf("guest vote: %v", err)
	}
	if p, err = svc.Advance(ctx, p, host); err != nil {
		t.Fatalf("close: %v", err)
	}
	return svc, p, host, guest
}

func TestBreakTieFreezesOneOfTheTiedWinners(t *testing.T) {
	svc, p, host, guest := tiedClosedPoll(t)
	ctx := context.Background()

	before, _, err := svc.Results(ctx, p)
	if err != nil || len(before.WinnerIDs) != 2 {
		t.Fatalf("want a 2-way tie before breaking, got %v (err %v)", before.WinnerIDs, err)
	}
	if _, err := svc.BreakTie(ctx, p, guest); err == nil {
		t.Fatal("a non-host must not be able to break the tie")
	}
	p, err = svc.BreakTie(ctx, p, host)
	if err != nil {
		t.Fatalf("break tie: %v", err)
	}
	after, _, err := svc.Results(ctx, p)
	if err != nil {
		t.Fatalf("results: %v", err)
	}
	if len(after.WinnerIDs) != 1 || after.WinnerIDs[0] != p.WinnerNominationID {
		t.Fatalf("want the single frozen winner, got %v", after.WinnerIDs)
	}
	if len(after.TiedIDs) != 2 {
		t.Fatalf("want the 2 co-winners kept in TiedIDs, got %v", after.TiedIDs)
	}
	if _, err := svc.BreakTie(ctx, p, host); err == nil {
		t.Fatal("breaking an already-broken tie should conflict")
	}
}

func TestBreakTieWithoutTieConflicts(t *testing.T) {
	svc, st := newSvc(t)
	ctx := context.Background()
	p, host, _ := svc.CreatePoll(ctx, baseInput())
	nominate(t, svc, p, host, "a", "b")
	p, _ = svc.Advance(ctx, p, host)
	noms, _ := st.ListNominations(ctx, p.ID)
	if err := svc.CastVotes(ctx, p, host, map[string]int{noms[0].ID: 1}); err != nil {
		t.Fatalf("vote: %v", err)
	}
	p, _ = svc.Advance(ctx, p, host)
	if _, err := svc.BreakTie(ctx, p, host); err == nil {
		t.Fatal("a clear winner has no tie to break")
	}
}

// A ballot checked against a poll loaded before it closed must not be recorded.
func TestVoteWithStalePollAfterClose(t *testing.T) {
	svc, st := newSvc(t)
	ctx := context.Background()
	p, host, err := svc.CreatePoll(ctx, baseInput())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	nominate(t, svc, p, host, "a", "b")
	if p, err = svc.Advance(ctx, p, host); err != nil {
		t.Fatalf("open voting: %v", err)
	}
	stale := *p
	if _, err := svc.Advance(ctx, p, host); err != nil {
		t.Fatalf("close: %v", err)
	}
	noms, _ := st.ListNominations(ctx, p.ID)
	err = svc.CastVotes(ctx, &stale, host, map[string]int{noms[0].ID: 1})
	var pe *poll.Error
	if !errors.As(err, &pe) || pe.Code != 409 {
		t.Fatalf("late vote error = %v, want a 409", err)
	}
	if votes, _ := st.ListVotes(ctx, p.ID); len(votes) != 0 {
		t.Fatalf("late vote was recorded: %+v", votes)
	}
}

func TestNominationCapCountsOtherPeoplesTitles(t *testing.T) {
	svc, _ := newSvc(t)
	ctx := context.Background()
	in := baseInput()
	in.SubmissionRules = poll.SubmissionRules{Max: 1}
	p, host, err := svc.CreatePoll(ctx, in)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	guest, err := svc.Join(ctx, p, "Bob", "")
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	nominate(t, svc, p, host, "a")
	nominate(t, svc, p, guest, "b")
	if _, err := svc.SubmitNomination(ctx, p, guest, "a"); err == nil {
		t.Fatal("backing someone else's title should count toward the cap")
	}
	nominate(t, svc, p, guest, "b") // re-affirming your own is still fine
}

// The library lookup takes time, so round 1 can end between loading the poll and
// saving the nomination. Late changes must not alter the ballot.
func TestNominationsWithStalePollAfterAdvance(t *testing.T) {
	svc, st := newSvc(t)
	ctx := context.Background()
	p, host, err := svc.CreatePoll(ctx, baseInput())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	nominate(t, svc, p, host, "a", "b")
	stale := *p
	if _, err := svc.Advance(ctx, p, host); err != nil {
		t.Fatalf("open voting: %v", err)
	}
	before, _ := st.ListNominations(ctx, p.ID)

	wantConflict := func(what string, err error) {
		t.Helper()
		var pe *poll.Error
		if !errors.As(err, &pe) || pe.Code != 409 {
			t.Fatalf("%s error = %v, want a 409", what, err)
		}
	}
	_, err = svc.SubmitNomination(ctx, &stale, host, "c")
	wantConflict("late nomination", err)
	wantConflict("late withdrawal", svc.WithdrawNomination(ctx, &stale, host, before[0].ID))

	if after, _ := st.ListNominations(ctx, p.ID); len(after) != 2 {
		t.Fatalf("ballot changed after voting opened: %+v", after)
	}
}

func TestMaxAgeLimitsTimers(t *testing.T) {
	svc, _ := newSvc(t)
	svc.MaxAge = 7 * 24 * time.Hour
	ctx := context.Background()
	at := func(d time.Duration) *time.Time { v := time.Now().Add(d); return &v }
	const day = 24 * time.Hour

	cases := map[string]struct {
		set func(*poll.CreatePollInput)
		ok  bool
	}{
		"scheduled inside": {func(in *poll.CreatePollInput) {
			in.DeadlineMode, in.Round1ClosesAt, in.Round2ClosesAt = poll.DeadlineScheduled, at(3*day), at(6*day)
		}, true},
		"scheduled past": {func(in *poll.CreatePollInput) {
			in.DeadlineMode, in.Round1ClosesAt, in.Round2ClosesAt = poll.DeadlineScheduled, at(3*day), at(8*day)
		}, false},
		"quick rounds add up past": {func(in *poll.CreatePollInput) {
			in.DeadlineMode, in.Round1DurationSec, in.Round2DurationSec = poll.DeadlineQuick, 4*86400, 4*86400
		}, false},
	}
	for name, c := range cases {
		in := baseInput()
		c.set(&in)
		if _, _, err := svc.CreatePoll(ctx, in); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", name, err, c.ok)
		}
	}

	in := baseInput()
	in.DeadlineMode, in.Round1ClosesAt = poll.DeadlineScheduled, at(6*day+12*time.Hour)
	p, host, err := svc.CreatePoll(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ExtendTimer(ctx, p, host, 3600); err != nil {
		t.Fatalf("extend within the limit: %v", err)
	}
	if _, err := svc.ExtendTimer(ctx, p, host, 86400); err == nil {
		t.Fatal("extending past the limit should fail")
	}
}

func TestStartTimerStopsAtMaxAge(t *testing.T) {
	svc, _ := newSvc(t)
	svc.MaxAge = 7 * 24 * time.Hour
	ctx := context.Background()
	in := baseInput()
	in.DeadlineMode, in.Round1DurationSec = poll.DeadlineQuick, 3600
	p, host, err := svc.CreatePoll(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	p.CreatedAt = time.Now().Add(-svc.MaxAge + time.Minute) // a minute left
	if _, err := svc.StartTimer(ctx, p, host); err != nil {
		t.Fatal(err)
	}
	near(t, "capped timer", int(time.Until(*p.Round1ClosesAt).Seconds()), 60, 3)
}

func TestCloseExpired(t *testing.T) {
	svc, st := newSvc(t)
	ctx := context.Background()
	nominating, h1, err := svc.CreatePoll(ctx, baseInput())
	if err != nil {
		t.Fatal(err)
	}
	nominate(t, svc, nominating, h1, "a")
	voting, h2, err := svc.CreatePoll(ctx, baseInput())
	if err != nil {
		t.Fatal(err)
	}
	nominate(t, svc, voting, h2, "a", "b")
	if _, err := svc.Advance(ctx, voting, h2); err != nil {
		t.Fatal(err)
	}
	noms, _ := st.ListNominations(ctx, voting.ID)
	if err := svc.CastVotes(ctx, voting, h2, map[string]int{noms[1].ID: 1}); err != nil {
		t.Fatal(err)
	}

	expire := func(after time.Duration) int {
		t.Helper()
		ids, err := svc.CloseExpired(ctx, time.Now().Add(after))
		if err != nil {
			t.Fatal(err)
		}
		return len(ids)
	}
	const day = 24 * time.Hour
	if n := expire(30 * day); n != 0 {
		t.Fatalf("no limit set, but closed %d", n)
	}
	svc.MaxAge = 7 * day
	if n := expire(6 * day); n != 0 {
		t.Fatalf("closed %d polls early", n)
	}
	if n := expire(8 * day); n != 2 {
		t.Fatalf("closed %d polls, want 2", n)
	}
	if n := expire(8 * day); n != 0 {
		t.Fatalf("closed %d polls twice", n)
	}

	for _, want := range []struct {
		id      string
		winners int
	}{{nominating.ID, 0}, {voting.ID, 1}} { // votes cast still count
		p, _ := st.GetPollByID(ctx, want.id)
		if p.Status != poll.StatusClosed || p.ClosedAt == nil {
			t.Fatalf("poll not closed: %+v", p)
		}
		res, _, err := svc.Results(ctx, p)
		if err != nil || len(res.WinnerIDs) != want.winners {
			t.Fatalf("winners = %v (err %v), want %d", res.WinnerIDs, err, want.winners)
		}
	}
}
