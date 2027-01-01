package service

// The write executor (Task 7b): PutObject and DeleteObject, during Serve
// only, on Serve's cache handle. One write of a calendar runs at a time, and
// never beside the syncer's pass of that calendar (calLocks). A write
// refreshes the object's rows from Proton, checks that their key packets are
// the ones it cached (ruling M4-R17), evaluates the precondition on the fresh
// state, plans (writeplan.go), sends the plan in one Sync call that is never
// sent again, reads the rows back and stores them (ApplyWrite, Proton's
// listed rows only). It answers success only when the rows read back show
// what it sent (constraints, write flow M4-R5).

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	gpa "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/cards"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// Precondition is a write's HTTP precondition. IfMatch is the If-Match
// value: "*" for "the object exists", or a comma-separated list of ETags as
// the read API returns them (quoted), one of which must be the object's by
// strong comparison (a weak tag never holds, RFC 9110 §13.1.1); "" for
// none. IfNoneMatchAny is If-None-Match: * (the object must not exist);
// IfNoneMatch is an If-None-Match naming ETags: the object, if it exists,
// must have none of them (weak comparison, RFC 9110 §13.1.2; a missing
// object passes).
type Precondition struct {
	IfMatch        string   `json:"if_match,omitempty"`
	IfNoneMatchAny bool     `json:"if_none_match_any,omitempty"`
	IfNoneMatch    []string `json:"if_none_match,omitempty"`
}

// weakEqual compares two entity tags weakly: W/ ignored.
func weakEqual(a, b string) bool {
	return strings.TrimPrefix(a, "W/") == strings.TrimPrefix(b, "W/")
}

// PutResult is a successful PUT: Created when the event is new (CalDAV
// 201), else it was updated or left as it was (204). No ETag: the object is
// what Proton stored, which the client reads again.
type PutResult struct {
	Created bool `json:"created"`
}

// The causes of the errors the writes return, each in an *exitcode.Error
// (test with errors.Is or errors.As).
var (
	// ErrNotServing: writes run only during Serve, on its cache handle
	// (CalDAV: 503).
	ErrNotServing = errors.New("writes need pcb serve running for the logged account")
	// ErrPreconditionFailed: If-Match or If-None-Match does not hold on the
	// object as Proton has it now (CalDAV: 412).
	ErrPreconditionFailed = errors.New("the object does not match the request's precondition")
	// ErrNotWritable: the write gate refuses the calendar, decided from
	// good data (rulings M4-R1, M4-R39; CalDAV: 403 need-privileges).
	ErrNotWritable = errors.New("the calendar is read only")
	// ErrGateUndecided: the write gate cannot be decided now (ruling
	// M4-R39): the calendar's keys did not unlock, or the passphrase
	// signature cannot be checked. Unavailable (CalDAV: 503).
	ErrGateUndecided = errors.New("whether the calendar may be written cannot be checked now")
	// ErrNoSuchObject: no object has that name in the calendar (CalDAV:
	// 404).
	ErrNoSuchObject = errors.New("no such object in the calendar")
	// ErrWriteNotConfirmed: Proton may or may not hold the write, or holds
	// part of it, or answered success but stored something else (a dropped
	// edit): the rows read back do not show it. The cache holds what Proton
	// has, if it could be read (CalDAV: 503, the client reads again).
	ErrWriteNotConfirmed = errors.New("the write was not confirmed by Proton")
	// ErrWriteNotSent: the write's preparation (the wait for the
	// calendar's lock, the keys, the refresh from Proton, the plan) ran
	// past its budget, so nothing was sent (ruling M4-R42). Unavailable
	// (CalDAV: 503).
	ErrWriteNotSent = errors.New("the write was not sent: preparing it took too long")
	// ErrHumanVerification: Proton asks for a human verification before it
	// answers the write's calls (422, code 9001); a person must complete it
	// in the Proton web app (ruling M4-R44). Unavailable (CalDAV: 503),
	// never a refusal.
	ErrHumanVerification = errors.New("a human verification is needed before Proton accepts writes")
	// ErrUIDStoredOtherwise: the PUT's UID (its TEXT value) is the cached
	// UID of the object at the requested name once that one is unescaped
	// too: a row whose column holds an escaped form, which Proton never
	// writes itself (it stores a UID unescaped, SPEC §5.3) but another
	// client's parts may disagree with. The same object, which pcb cannot
	// rewrite while the forms diverge. Unavailable (CalDAV: 503), never a
	// 409 naming the object itself.
	ErrUIDStoredOtherwise = errors.New("the event's UID is stored by Proton in another form than its text, so pcb cannot rewrite it yet")
)

// UIDConflictError: the PUT's UID lives at another name of the calendar,
// or the name holds another UID (CalDAV: 409 no-uid-conflict). Href is the
// name, within the calendar, of the object holding the UID: the adapter
// prefixes the calendar's path.
type UIDConflictError struct {
	Href string
}

func (e *UIDConflictError) Error() string {
	return "the event's UID or name is already used by another object of the calendar"
}

// The pcb preconditions of the executor's refusals, beside the planner's.
const (
	// RefuseProtonRefused: Proton refused the write, whole or one entry of
	// it (constraints, write flow); the reason gives its code only.
	RefuseProtonRefused = "pcb:proton-refused"
	// RefuseBadName: the resource name cannot name an object.
	RefuseBadName = "pcb:bad-resource-name"
)

// maxNameBytes bounds a client-chosen resource name.
const maxNameBytes = 255

// A write's time budget (ruling M4-R42): it runs within MaxWriteDuration,
// which the CalDAV adapter keeps its answer deliverable for, past the
// listener's own write timeout.
const (
	// preSendBudget bounds what precedes the Sync call: the wait for the
	// calendar's lock (the syncer may hold it through a GET's backoff),
	// the keys, the refresh from Proton and the plan. Past it the write
	// answers ErrWriteNotSent and sends nothing.
	preSendBudget = 20 * time.Second
	// sendBudget bounds the Sync call, a renewed session and the one
	// resend after a 401 included; past it the call is ambiguous and read
	// back.
	sendBudget = 60 * time.Second
	// readBackTimeout bounds what follows the Sync call: the pins, the
	// read-back and the store. It runs even when the caller hung up, so the
	// cache holds what Proton has.
	readBackTimeout = 30 * time.Second
)

// MaxWriteDuration bounds how long PutObject and DeleteObject run once
// they have the body: the CalDAV adapter keeps the response writable at
// least that long (ruling M4-R42).
//
// A new meeting whose guests are not told in the end takes the longest: its
// preparation, its turn, its guests' lookups (lookupBudgets) and its second
// preparation, each in pre-send budgets; its create, sent and read back, and
// read again when the cache could not store it; its emails (inviteSend) and the
// read back of one cut short, or the delete of its draft; then its row read
// again and deleted. Around them the records of the run, in its journal and the
// activity, share one budget, however many its emails (inviteRecords). A save
// that adds changed dates to a series takes as long.
//
// The others take less: a change without a create, whose write is a preparation
// and a write's two budgets; deleting an invitation that is declined first is
// two preparations, the email and its read back, the status write, then a
// delete's three budgets.
const MaxWriteDuration = (3+lookupBudgets)*preSendBudget + (sendBudget + 2*readBackTimeout) +
	(inviteSend + readBackTimeout) + (readBackTimeout + sendBudget + readBackTimeout) + inviteRecords

func writeFail(code exitcode.Code, cause error, hint string) *exitcode.Error {
	return &exitcode.Error{Code: code, Err: cause, Hint: hint}
}

func notServing() error {
	return writeFail(exitcode.Blocked, ErrNotServing, "run pcb serve")
}

func preconditionFailed() error {
	return writeFail(exitcode.Usage, ErrPreconditionFailed, "read the object again, then retry the change")
}

func notWritable() error {
	return writeFail(exitcode.Usage, ErrNotWritable, "the calendar is not yours to write to, or its keys could not be checked; pcb calendar list shows it read only")
}

func gateUndecided() error {
	return writeFail(exitcode.Blocked, ErrGateUndecided, "retry later; pcb calendar list shows the calendar's keys")
}

// gateError maps a gate that is not open.
func gateError(g calendar.Gate) error {
	if g == calendar.GateClosed {
		return notWritable()
	}
	return gateUndecided()
}

func noSuchObject() error {
	return writeFail(exitcode.Usage, ErrNoSuchObject, "list the calendar again")
}

func uidConflict(href string) error {
	return writeFail(exitcode.Usage, &UIDConflictError{Href: href}, "change the object at its own name")
}

func uidStoredOtherwise() error {
	return writeFail(exitcode.Blocked, ErrUIDStoredOtherwise, "edit the event in the Proton web app")
}

func refusal(r *WriteRefusal) error {
	return writeFail(exitcode.Usage, r, "pcb does not write this change to Proton; make it in the Proton web app")
}

func notSentInTime() error {
	return writeFail(exitcode.Blocked, ErrWriteNotSent, "retry the change: the calendar was busy or Proton was slow")
}

func humanVerification() error {
	return writeFail(exitcode.Blocked, ErrHumanVerification, "open the Proton web app from this network and complete its verification, then retry the change")
}

// humanVerificationAsked reports whether err is Proton asking for a human
// verification (422, code 9001), or joins such an answer with others.
func humanVerificationAsked(err error) bool {
	var ae *api.Error
	if errors.As(err, &ae) && ae.Code == api.CodeHumanVerification {
		return true
	}
	// errors.As stops at the first answer joined.
	var joined interface{ Unwrap() []error }
	return errors.As(err, &joined) && slices.ContainsFunc(joined.Unwrap(), humanVerificationAsked)
}

func notConfirmed() error {
	return writeFail(exitcode.Blocked, ErrWriteNotConfirmed, "read the calendar again: it shows what Proton holds; retry the change if it is missing")
}

func protonRefused(status, code int) error {
	reason := fmt.Sprintf("Proton refused the write (code %d)", code)
	if code == 0 {
		reason = fmt.Sprintf("Proton refused the write (HTTP %d)", status)
	}
	return refusal(refused(RefuseProtonRefused, reason))
}

// planFault is a plan that failed without refusing: a bug or broken keys,
// never the client's body.
func planFault() error {
	return blocked("the write could not be prepared", "run pcb doctor; if it persists, report it without any event content")
}

// planError maps what Plan or PlanDelete returned.
func planError(err error) error {
	var r *WriteRefusal
	if errors.As(err, &r) {
		return refusal(r)
	}
	return planFault()
}

// quoted is a double-quoted part of an error message, closed or not.
var quoted = regexp.MustCompile(`"(?:[^"\\]|\\.)*(?:"|\\?$)`)

// loggedCause is err's message as the log may hold it: a parser quotes what
// it could not read, which may be an event's content.
func loggedCause(err error) string {
	return quoted.ReplaceAllLiteralString(err.Error(), `"…"`)
}

// planError is planError, logging the cause of a fault: the client is told
// the same whatever it was.
func (w *write) planError(err error) error {
	var r *WriteRefusal
	if !errors.As(err, &r) {
		w.log.Warn("a write could not be prepared", "calendar", w.calID, "cause", loggedCause(err))
	}
	return planError(err)
}

// ProtonRetryAfter is how long Proton asked to wait before the next
// request, as err carries it (a 429's Retry-After), 0 when it says nothing:
// for the adapter's Retry-After on a 503. A login the guard refused as too
// soon (a relogin during a recorded Retry-After) gives the guard's wait.
func ProtonRetryAfter(err error) time.Duration {
	if d := retryAfter(err); d > 0 {
		return d
	}
	d, _ := loginWait(err)
	return d
}

// ObjectName is uid's canonical resource name: the UID when it is 1 to 200
// bytes of [A-Za-z0-9._@-] (Thunderbird's own names, E08 §4.4), else "~"
// and its unpadded base64url; then ".ics".
func ObjectName(uid string) string {
	if plainUID(uid) {
		return uid + ".ics"
	}
	return "~" + base64.RawURLEncoding.EncodeToString([]byte(uid)) + ".ics"
}

// UIDOfName is ObjectName's inverse, exact: false for a name that is not
// the canonical name of a UID.
func UIDOfName(name string) (string, bool) {
	stem, ok := strings.CutSuffix(name, ".ics")
	if !ok {
		return "", false
	}
	uid := stem
	if enc, encoded := strings.CutPrefix(stem, "~"); encoded {
		b, err := base64.RawURLEncoding.Strict().DecodeString(enc)
		if err != nil {
			return "", false
		}
		uid = string(b)
	}
	if uid == "" || ObjectName(uid) != name {
		return "", false
	}
	return uid, true
}

func plainUID(uid string) bool {
	if uid == "" || len(uid) > 200 {
		return false
	}
	for i := range len(uid) {
		switch c := uid[i]; {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '.', c == '_', c == '@', c == '-':
		default:
			return false
		}
	}
	return true
}

// validName reports whether a client-chosen resource name can be recorded
// as an alias: 1 to maxNameBytes bytes of UTF-8, no "/", no control
// character, not "." or "..".
func validName(name string) bool {
	return len(name) <= maxNameBytes && wellFormedName(name)
}

// wellFormedName is validName without the length bound: what any name a
// write targets must be. A name a UID is served at (canonical or
// alternative) may be longer than maxNameBytes and is always well formed;
// the bound applies only to a name about to become an alias.
func wellFormedName(name string) bool {
	if name == "" || name == "." || name == ".." || !utf8.ValidString(name) {
		return false
	}
	return !strings.ContainsFunc(name, func(r rune) bool { return r == '/' || r < 0x20 || r == 0x7f })
}

// derivedName reports whether name is the canonical or the alternative
// name of some UID: a name pcb derives, which may be served (any length).
func derivedName(name string) bool {
	if _, ok := UIDOfName(name); ok {
		return true
	}
	_, ok := uidOfAlternativeName(name)
	return ok
}

// calLocks serialises, per calendar, the writes and the syncer's pass of
// that calendar (syncer.Options.Lock). Each lock is a one-slot semaphore, so
// waiting for it ends with the waiter's ctx.
//
// A holder keeps the lock across its Proton requests: a write across its
// refresh, its Sync call and its read-back, the syncer across its pass of
// the calendar. A GET among them may sleep through the client's backoff (a
// 429's Retry-After, up to 60 s and 3 tries, or a 5xx retry) with the lock
// held: releasing it there would let the other side store rows between the
// write's refresh and its plan, or between its call and its read-back. A
// waiter whose ctx ends meanwhile gives up with the unavailable class.
type calLocks struct {
	mu sync.Mutex
	m  map[string]chan struct{}
	// waiting, when set (tests), is called when a write finds its
	// calendar's lock taken, before it waits for it.
	waiting func(calID string)
}

// lock takes calendar calID's lock and returns its release; waiting is
// called first when the lock is taken. It returns ctx's error when ctx ends
// before the lock is free.
func (c *calLocks) lock(ctx context.Context, calID string, waiting func(string)) (func(), error) {
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string]chan struct{}{}
	}
	slot := c.m[calID]
	if slot == nil {
		slot = make(chan struct{}, 1)
		c.m[calID] = slot
	}
	c.mu.Unlock()
	release := func() { <-slot }
	select {
	case slot <- struct{}{}:
		return release, nil
	default:
	}
	if waiting != nil {
		waiting(calID)
	}
	select {
	case slot <- struct{}{}:
		return release, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// write is one write in progress: the calendar, Serve's account and logger,
// and the calendar's lock, held until unlock, which may be called again.
type write struct {
	calID, account string
	typ            calendar.Type // the cached type, for the gate
	log            *slog.Logger
	unlock         func()
	// unstored: the last write landed, and the cache does not hold it (execute).
	unstored bool
}

// onWriter runs fn on Serve's cache handle, held so that Serve does not
// close it meanwhile; ErrNotServing outside Serve or when another account
// is logged in. fn must not call Proton.
func (l *Local) onWriter(fn func(db *cache.Cache, s *served) error) error {
	l.smu.RLock()
	defer l.smu.RUnlock()
	s := l.served
	if s == nil {
		return notServing()
	}
	st, err := store.LoadState(l.o.Dirs.State)
	if err != nil {
		return stateError(err)
	}
	if st.AccountID != s.account {
		return notServing()
	}
	return fn(s.db, s)
}

// beginWrite checks the calendar (synced, write gate) and takes its lock.
func (l *Local) beginWrite(ctx context.Context, calID string) (*write, error) {
	w := &write{calID: calID}
	var typ calendar.Type
	err := l.onWriter(func(db *cache.Cache, s *served) error {
		w.account, w.log = s.account, s.log
		c, err := l.syncedCalendar(ctx, db, calID)
		typ = calendar.ParseType(c.Type)
		w.typ = typ
		return l.fail(err)
	})
	if err != nil {
		return nil, err
	}
	if err := l.ensureKeys(ctx, map[string]calendar.Type{calID: typ}); err != nil {
		return nil, err
	}
	ck := l.r.calKeys(calID)
	if ck == nil {
		return nil, errKeysDropped()
	}
	if ck.gate != calendar.GateOpen {
		return nil, gateError(ck.gate)
	}
	unlock, err := l.cals.lock(ctx, calID, l.cals.waiting)
	if err != nil {
		return nil, l.fail(err)
	}
	w.unlock = sync.OnceFunc(unlock)
	return w, nil
}

// objectState is an object as the cache holds it after the refresh: its
// rows, the UID a name stands for and whether that UID has rows, and the
// calendar's served names (names.go).
type objectState struct {
	group    cache.Group
	live     bool
	nameUID  string // the UID the requested name stands for, "" if none
	nameLive bool   // nameUID has rows
	names    nameIndex
	// moved is the UID served at its alternative name because the read
	// UID's alias holds its canonical name, when that UID has rows or a
	// tombstone (a client knows its href); "" if none (ruling M4-R41).
	moved string
}

// displacedBy returns the aliases to record beside uid's new alias at name
// so that no other object's href moves (ruling M4-R41): when uid's alias
// moves from the canonical name of a UID served at its alternative name
// because of it, that UID keeps its alternative name as its own alias.
func (s objectState) displacedBy(uid, name string) map[string]string {
	if s.moved == "" || s.names.alias[uid] == name {
		return nil
	}
	return map[string]string{s.moved: alternativeName(s.moved)}
}

// hrefOf is the name a UID is served at (names.served).
func (s objectState) hrefOf(uid string) string { return s.names.served(uid) }

// read returns the cached state of uid, and the UID name stands for
// (names.standsFor: its alias, else the UID it is the canonical or the
// alternative name of).
func (l *Local) read(ctx context.Context, w *write, uid, name string) (objectState, error) {
	var st objectState
	err := l.onWriter(func(db *cache.Cache, _ *served) error {
		return l.cacheFail(db.Snapshot(ctx, w.calID, func(v cache.View) error {
			var err error
			if uid != "" {
				if st.group, st.live, err = v.Group(uid); err != nil {
					return err
				}
			}
			aliases, err := v.AliasesFor()
			if err != nil {
				return err
			}
			st.names = newNames(aliases)
			st.nameUID = st.names.standsFor(name)
			if st.nameUID != "" {
				if _, st.nameLive, err = v.Group(st.nameUID); err != nil {
					return err
				}
			}
			st.moved, err = movedBy(v, st.names, uid)
			return err
		}))
	})
	if !st.live {
		st.group = cache.Group{UID: uid}
	}
	return st, err
}

// movedBy is the UID that the alias of uid keeps at its alternative name:
// the UID whose canonical name that alias is, with no alias of its own,
// known to a client (rows or a tombstone); "" if none.
func movedBy(v cache.View, n nameIndex, uid string) (string, error) {
	held, ok := n.alias[uid]
	if !ok {
		return "", nil
	}
	x, ok := UIDOfName(held)
	if !ok || x == uid {
		return "", nil
	}
	if _, aliased := n.alias[x]; aliased {
		return "", nil
	}
	if _, live, err := v.Group(x); err != nil || live {
		return x, err
	}
	_, deleted, err := v.ChangedSince(0)
	if err != nil || !slices.Contains(deleted, x) {
		return "", err
	}
	return x, nil
}

// listRows reads uid's rows from Proton (ListByUID), on the session of
// Serve's account. Only the rows of uid itself are kept (ruling M4-R45):
// a row of another UID in the answer is not the object written, it is
// ignored and logged (its ID, no content).
func (l *Local) listRows(ctx context.Context, w *write, uid string) ([]events.Row, error) {
	var rows []events.Row
	verify := false
	err := l.withSession(ctx, func(ctx context.Context, c *api.Client, acc store.Account) error {
		if acc.ID != w.account {
			return otherAccount()
		}
		var err error
		rows, err = events.ListByUID(ctx, c, w.calID, uid)
		verify = humanVerificationAsked(err)
		return err
	})
	if verify {
		l.noteHuman(hvWrite)
		w.log.Warn("Proton asks for a human verification: a person must complete it in the Proton web app before pcb can write", "calendar", w.calID)
		return nil, humanVerification()
	}
	if err != nil {
		return nil, err
	}
	own := rows[:0:0]
	var other []string
	for _, r := range rows {
		if r.UID == uid {
			own = append(own, r)
		} else {
			other = append(other, r.ID)
		}
	}
	if len(other) > 0 {
		w.log.Warn("Proton listed rows of another UID for a write's UID: they are ignored", "calendar", w.calID, "rows", len(other), "ids", strings.Join(other, ","))
	}
	return own, nil
}

func otherAccount() error {
	return final("pcb is now logged in to another Proton account than pcb serve started with", "restart pcb serve")
}

// storeRows makes rows, as ListByUID returned them, the cached content of uid
// (ApplyWrite: the feed cursor is left alone).
func (l *Local) storeRows(ctx context.Context, w *write, uid string, rows []events.Row) error {
	return l.storeRowsPinned(ctx, w, uid, rows, nil)
}

// storeRowsPinned is storeRows that first pins the rows of pins that have
// no pin yet (ruling M4-R36: a create's rows, with the packets sent).
func (l *Local) storeRowsPinned(ctx context.Context, w *write, uid string, rows []events.Row, pins map[string]cache.Pin) error {
	out := make([]cache.Row, len(rows))
	for i, r := range rows {
		out[i] = cache.Row{ID: r.ID, UID: r.UID, Start: r.Start, End: r.End, FullDay: r.FullDay,
			RecurrenceID: r.RecurrenceID, RRule: r.RRule, LastEditTime: r.LastEditTime, Raw: r.Raw}
	}
	return l.onWriter(func(db *cache.Cache, _ *served) error {
		_, err := db.ApplyWritePinned(ctx, w.calID, uid, out, pins, l.o.Now())
		return l.cacheFail(err)
	})
}

// pinned returns the pins of the rows ids (ruling M4-R30).
func (l *Local) pinned(ctx context.Context, w *write, ids []string) (map[string]cache.Pin, error) {
	var out map[string]cache.Pin
	err := l.onWriter(func(db *cache.Cache, _ *served) error {
		return l.cacheFail(db.Snapshot(ctx, w.calID, func(v cache.View) error {
			var err error
			out, err = v.Pins(ids)
			return err
		}))
	})
	return out, err
}

func rowIDs(rows []events.Row) []string {
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	return ids
}

func storedIDs(g cache.Group) []string {
	ids := make([]string, len(g.Rows))
	for i, r := range g.Rows {
		ids[i] = r.ID
	}
	return ids
}

// packetDiff names the first key packet of got that is not want's
// (cache.SamePacket), "" when none.
func packetDiff(want, got cache.Pin) string {
	switch {
	case !cache.SamePacket(want.Shared, got.Shared):
		return "SharedKeyPacket"
	case !cache.SamePacket(want.Calendar, got.Calendar):
		return "CalendarKeyPacket"
	case !cache.SamePacket(want.Address, got.Address):
		return "AddressKeyPacket"
	}
	return ""
}

// changedPackets returns the ID of a refreshed row whose key packets differ
// from its pin, the packets the cache first stored for it (ruling M4-R30:
// Proton never changes a row's key packets, research B.5, except Proton's
// upgrade of an answered Proton invitation, issue #134; so a later sync
// pass storing other ones does not move the pin), and which packet; "" when
// none does. A row never stored has no pin: it is pinned when stored.
func changedPackets(pins map[string]cache.Pin, fresh []events.Row) (id, field string) {
	for _, r := range fresh {
		old, ok := pins[r.ID]
		if !ok {
			continue
		}
		if f := packetDiff(old, cache.PinOf(r.Raw)); f != "" {
			return r.ID, f
		}
	}
	return "", ""
}

// accountURLKey marks a request's context as come on an account's own
// URLs (WithAccountURL).
type accountURLKey struct{}

// WithAccountURL marks ctx as a request on an account's own URLs
// (/dav/<local-id>/, AccountPath); the CalDAV server marks those requests,
// never the compatibility URLs'. Mark every request, reads included:
//   - only a marked PUT answers an invitation (ruling S4): the compatibility
//     URLs choose the account by password, which OPTIONS does not carry, so
//     calendar-auto-schedule is never advertised there and Thunderbird sends
//     its own reply by email;
//   - while the invites switch is on, the mark also selects the bodies, ETags
//     and sync tokens of every read (Local.switches). Were only writes marked,
//     the ETag a client read would never match at its next PUT.
func WithAccountURL(ctx context.Context) context.Context {
	return context.WithValue(ctx, accountURLKey{}, true)
}

// viaAccountURL reports whether ctx is a request WithAccountURL marked.
func viaAccountURL(ctx context.Context) bool {
	on, _ := ctx.Value(accountURLKey{}).(bool)
	return on
}

// writeDefaults are a plan's calendar inputs: the default notifications,
// the sealing keys, the write time, the account's addresses, and whether
// an invitation's PARTSTAT is an answer and a meeting's guests are emailed:
// the switch (answers, invites) is on and ctx is a request on the account's
// own URLs (ruling S4). Invites is never set without answers, nor in a
// calendar pcb cannot invite from (canInvite), as in the served view.
func writeDefaults(ctx context.Context, a *calendar.Access, now time.Time, own func(string) bool, answers, invites bool) Defaults {
	conv := func(ns []calendar.Notification) []ical.Notification {
		if ns == nil {
			return nil
		}
		out := make([]ical.Notification, len(ns))
		for i, n := range ns {
			out[i] = ical.Notification{Type: n.Type, Trigger: n.Trigger}
		}
		return out
	}
	answers = answers && viaAccountURL(ctx)
	return Defaults{PartDay: conv(a.Settings.DefaultPartDayNotifications), FullDay: conv(a.Settings.DefaultFullDayNotifications),
		Signer: a.Signer, CalendarPrimary: a.Primary, Now: now, Own: own, Answers: answers, Invites: answers && invites && canInvite(a)}
}

// addressOf is the account's address a calendar belongs to
// (Access.AddressID), zero when the keys hold none. The keys' lock is held
// (withKeys).
func (l *Local) addressOf(a *calendar.Access) gpa.Address {
	for _, addr := range l.r.ks.u.Addresses {
		if addr.ID == a.AddressID {
			return addr
		}
	}
	return gpa.Address{}
}

// planned is a plan and what sending it needs.
type planned struct {
	WritePlan
	memberID string
	// stale: the save's precondition does not hold, and only the canonical
	// addresses of the guests it adds tell whether it repeats the last one
	// (Local.repeatedSave). It never runs.
	stale bool
}

// withKeys runs fn on the calendar's keys as held now (Access and the
// group keys of the render), under kmu.
func (l *Local) withKeys(w *write, fn func(*calendar.Access, GroupKeys) error) error {
	l.r.kmu.RLock()
	defer l.r.kmu.RUnlock()
	ks := l.r.ks
	if ks == nil || ks.account != w.account || ks.cals[w.calID] == nil || ks.cals[w.calID].access == nil {
		return errKeysDropped()
	}
	a := ks.cals[w.calID].access
	return fn(a, GroupKeys{Calendar: a.KR, Addresses: ks.u.AddrKRs, Own: func(email string) *crypto.KeyRing {
		return ks.own[strings.ToLower(email)]
	}, Trusted: func(email string) *crypto.KeyRing {
		return ks.trusted[strings.ToLower(email)]
	}})
}

// plan runs fn on the calendar's keys, as held now, and the group opened
// with them; the write gate is checked again on those keys.
func (l *Local) plan(w *write, g cache.Group, fn func(Group, *calendar.Access) (WritePlan, error)) (planned, error) {
	var out planned
	err := l.withKeys(w, func(a *calendar.Access, k GroupKeys) error {
		if g := a.Gate(w.typ); g != calendar.GateOpen {
			return gateError(g)
		}
		p, err := fn(OpenGroup(g, k), a)
		if err != nil {
			return w.planError(err)
		}
		out = planned{WritePlan: p, memberID: a.MemberID}
		return nil
	})
	return out, err
}

// planWith is plan for a write of the event uid, whose rows are g: fn gets its
// Defaults, under the switches answers and invites, with canonical as
// Defaults.Canonical.
func (l *Local) planWith(ctx context.Context, w *write, uid string, g cache.Group, answers, invites bool, canonical func(string) string, fn func(Group, Defaults) (WritePlan, error)) (planned, error) {
	own := l.ownFor(uid) // before l.plan: it takes the keys' lock itself
	rec, _ := l.aliasFor(uid)
	keyless, addresses := l.keylessAddresses(), l.accountAddresses(rec.Alias)
	var notTold []string
	for _, n := range l.notTold(w.calID, invites) {
		if n.UID == uid && !n.Added {
			notTold = append(notTold, n.Email)
		}
	}
	var kept store.InviteLog // unread, it says nothing (inviteUnsettled)
	if invites {
		kept, _ = l.invites.Load()
	}
	return l.plan(w, g, func(g Group, a *calendar.Access) (WritePlan, error) {
		d := writeDefaults(ctx, a, l.o.Now(), own, answers, invites)
		d.Keyless, d.Alias, d.Addresses, d.Organizer, d.Canonical, d.NotTold = keyless, rec.Alias, addresses, l.addressOf(a), canonical, notTold
		d.setTold(kept, w.calID, uid, d.Now)
		if l.defaultsHook != nil {
			l.defaultsHook(d)
		}
		return fn(g, d)
	})
}

// etagNow is the object's ETag under the calendar's keys as held now, as
// served under the switches (Local.switches of the request).
func (l *Local) etagNow(w *write, g cache.Group, answers, invites bool) (string, error) {
	ck := l.r.calKeys(w.calID)
	if ck == nil {
		return "", errKeysDropped()
	}
	return objectETag(g.Listed(), ck.view(answers, invites).telling(l.notTold(w.calID, invites))), nil
}

// checkPrecondition evaluates cond on the object at the requested name:
// exists, with ETag etag.
func checkPrecondition(cond Precondition, exists bool, etag string) error {
	switch {
	case cond.IfNoneMatchAny && exists:
		return preconditionFailed()
	case exists && slices.ContainsFunc(cond.IfNoneMatch, func(e string) bool { return weakEqual(e, etag) }):
		return preconditionFailed()
	case cond.IfMatch == "":
		return nil
	case !exists, !ifMatch(cond.IfMatch, etag):
		return preconditionFailed()
	}
	return nil
}

// ifMatch reports whether an If-Match value holds on an existing object
// whose ETag is etag (RFC 9110 §13.1.1): "*", or a comma-separated list of
// entity tags one of which is etag by strong comparison. The object's ETag
// is strong (objectETag), so a weak tag (W/"…") never equals it and never
// holds.
func ifMatch(value, etag string) bool {
	for _, e := range strings.Split(value, ",") {
		if e = strings.TrimSpace(e); e == "*" || e == etag {
			return true
		}
	}
	return false
}

// PutObject implements API.
func (l *Local) PutObject(ctx context.Context, calID, name string, body []byte, cond Precondition) (PutResult, error) {
	if l.closed.Load() {
		return PutResult{}, errClosed()
	}
	if err := l.waitingErr(); err != nil {
		return PutResult{}, err
	}
	if err := l.onWriter(func(*cache.Cache, *served) error { return nil }); err != nil {
		return PutResult{}, err
	}
	// A long name is refused here only when it cannot be a served name (it
	// could only become an alias); one that decodes as a UID's canonical
	// or alternative name goes on, and the bound applies if it is about to
	// be recorded as an alias.
	if !wellFormedName(name) || !validName(name) && !derivedName(name) {
		return PutResult{}, refusal(refused(RefuseBadName, "the resource name cannot name an event"))
	}
	// Lenient: an invitation's recurrence is only compared, never written,
	// so Proton's write subset does not bind it (invitations design §6.1).
	// A body that cannot be an invitation (invitedBy: its ORGANIZER absent
	// or the account's, or no ATTENDEE) is refused here, before any call,
	// as ParseWrite would; the planner refuses any other that it would
	// write.
	in, err := ical.ParseLenient(body)
	if err != nil {
		return PutResult{}, planError(asRefusal(err))
	}
	if in.Unwritable != nil && !claimsInvitation(in, l.ownAddresses()) {
		return PutResult{}, planError(asRefusal(in.Unwritable))
	}
	pre, cancel := l.preSendContext(ctx)
	defer cancel()
	w, err := l.beginWrite(pre, calID)
	if err != nil {
		return PutResult{}, l.unsent(ctx, pre, calID, err)
	}
	defer w.unlock()
	st, p, err := l.preparePut(ctx, pre, w, name, in, cond, nil)
	if err != nil {
		return PutResult{}, l.unsent(ctx, pre, calID, err)
	}
	switch {
	case p.stale:
		w.unlock()
		return PutResult{}, l.repeatedSave(ctx, calID, name, in, cond, firstPlan{WritePlan: p.WritePlan, w: w, group: st.group})
	case p.needsLookup():
		w.unlock() // it waits for its turn and asks Proton, then takes the lock itself
		return l.invite(ctx, calID, name, in.UID, &in, cond, firstPlan{WritePlan: p.WritePlan, w: w, group: st.group})
	case p.Answer != nil: // with its alarm changes, if any
		return PutResult{}, l.executeAnswer(ctx, w, in.UID, p)
	case len(p.Personal) > 0:
		if err := l.executePersonal(ctx, w, in.UID, p.Personal); err != nil {
			return PutResult{}, err
		}
		l.alarmsReplaced(ctx, calID, in.UID, p.Personal, nil)
		return PutResult{}, nil
	case len(p.Ops) == 0:
		return PutResult{}, nil
	}
	l.keepTold(ctx, w, p.LastTold)
	if err := l.execute(ctx, w, in.UID, st.group, p, false); err != nil {
		return PutResult{}, err
	}
	l.forgetNotTold(ctx, w, in.UID, nil)
	return PutResult{Created: p.Created}, nil
}

// claimsInvitation reports whether a VEVENT of in is an invitation by
// invitedBy (an exception without ATTENDEE lines judged with its master's):
// the body may be an invitation's echo. The stored rows decide (Plan);
// this only refuses a body that cannot be one before any call to Proton.
func claimsInvitation(in ical.Incoming, own func(string) bool) bool {
	var master *ical.Component
	if in.Master != nil {
		master = &in.Master.Comp
		if invitationComp(in.Master.Comp, nil, own) {
			return true
		}
	}
	for _, we := range in.Exceptions {
		if invitationComp(we.Comp, master, own) {
			return true
		}
	}
	return false
}

// preSendBudget is the budget of a write's preparation: preSendBudget, or
// the one a test set.
func (l *Local) preSendBudget() time.Duration {
	if l.preSend > 0 {
		return l.preSend
	}
	return preSendBudget
}

// errPreSendSpent is the cause of a write's preparation context once its
// budget is spent.
var errPreSendSpent = errors.New("the write's pre-send budget is spent")

// preSendContext is ctx, ended with cause errPreSendSpent once the pre-send
// budget is spent. It has no deadline on purpose: a rate limiter refuses at
// once a wait it predicts to pass a deadline, which would end the
// preparation before its budget did, with another cause.
func (l *Local) preSendContext(ctx context.Context) (context.Context, func()) {
	return budgetContext(ctx, l.preSendBudget())
}

// budgetContext is preSendContext for another budget (unsentWithin).
func budgetContext(ctx context.Context, budget time.Duration) (context.Context, func()) {
	pre, cancel := context.WithCancelCause(ctx)
	t := time.AfterFunc(budget, func() { cancel(errPreSendSpent) })
	return pre, func() {
		t.Stop()
		cancel(nil)
	}
}

// unsent maps what a write's preparation (on pre, from preSendContext)
// returned: once the budget is spent while the caller still waits,
// anything but a definite answer of the client's class (412, 409, 403, 404)
// is ErrWriteNotSent, logged. Nothing was sent either way.
func (l *Local) unsent(ctx, pre context.Context, calID string, err error) error {
	return l.unsentWithin(ctx, pre, l.preSendBudget(), calID, err)
}

// unsentWithin is unsent for a pre of that budget (budgetContext).
func (l *Local) unsentWithin(ctx, pre context.Context, budget time.Duration, calID string, err error) error {
	if !errors.Is(context.Cause(pre), errPreSendSpent) || ctx.Err() != nil || exitcode.From(err) == exitcode.Usage {
		return err
	}
	l.serveLog().Warn("a write was not sent: preparing it took longer than its budget (the calendar's lock or Proton's answers)",
		"calendar", calID, "budget", budget)
	return notSentInTime()
}

// sendable is pre's error, mapped, once it ended: the Sync call is never
// sent past the pre-send budget (ruling M4-R42).
func (l *Local) sendable(pre context.Context) error {
	if err := pre.Err(); err != nil {
		return l.fail(err)
	}
	return nil
}

// serveLog is Serve's logger, a discarding one outside Serve.
func (l *Local) serveLog() *slog.Logger {
	l.smu.RLock()
	defer l.smu.RUnlock()
	if l.served == nil {
		return slog.New(slog.DiscardHandler)
	}
	return l.served.log
}

// preparePut is PutObject up to the Sync call, on pre (ctx with the
// pre-send budget): the refresh, the checks, the plan, and for a create at
// a name of the client's, its alias. It returns the object's state and the
// plan; the plan's Ops and Personal are empty and its Answer nil when there
// is nothing to send.
//
// A refreshed row whose key packets differ from its pin (changedPackets)
// refuses a plan that sends parts (403 untrusted-key): refused before
// storing when the cached plan sends parts; refused after storing when
// only the fresh plan does (the sync passes store what Proton serves
// anyway, the pin stays what was first seen). A plan of alarms alone
// (Personal: PUT …/personal, an invitation's), or of an answer, is exempt:
// it sends no part and encrypts nothing to the row's session key, so a
// substituted packet learns nothing from it; Proton itself changes an
// invitation's packets when the account answers it in Proton's web app
// (E20, issue #134). The
// rows are then stored and the plan made again on them, as for any write.
// Planning may now seal parts to a row's fresh session key, in memory,
// before the refusal: those parts are discarded, never sent.
//
// canonical is Defaults.Canonical, nil before the guests were looked up. A
// plan that needsLookup is checked as one that sends parts, but no alias is
// recorded for it: it is not run as it is (Local.invite records it).
func (l *Local) preparePut(ctx, pre context.Context, w *write, name string, in ical.Incoming, cond Precondition, canonical func(string) string) (objectState, planned, error) {
	fresh, err := l.listRows(pre, w, in.UID)
	if err != nil {
		return objectState{}, planned{}, err
	}
	pins, err := l.pinned(pre, w, rowIDs(fresh))
	if err != nil {
		return objectState{}, planned{}, err
	}
	changed, field := changedPackets(pins, fresh)
	untrusted := func() (objectState, planned, error) {
		w.log.Warn("refusing a write: a row's key packet changed since pcb first stored it", "calendar", w.calID, "row", changed, "field", field)
		return objectState{}, planned{}, refusal(refused(RefuseUntrustedKey, "a key packet of the event changed since pcb read it"))
	}
	if changed == "" {
		if err := l.storeRows(pre, w, in.UID, fresh); err != nil {
			return objectState{}, planned{}, err
		}
	}
	sends := func(p planned) bool { return len(p.Ops) > 0 || p.needsLookup() }
	st, p, err := l.planPut(pre, w, name, in, cond, canonical)
	if err != nil {
		return objectState{}, planned{}, err
	}
	if changed != "" {
		// Planned first on what the cache holds: a plan that sends parts
		// is refused before anything of the refresh is stored.
		if p.stale {
			return objectState{}, planned{}, preconditionFailed()
		}
		if sends(p) {
			return untrusted()
		}
		if err := l.storeRows(pre, w, in.UID, fresh); err != nil {
			return objectState{}, planned{}, err
		}
		if st, p, err = l.planPut(pre, w, name, in, cond, canonical); err != nil {
			return objectState{}, planned{}, err
		}
		if p.stale {
			return objectState{}, planned{}, preconditionFailed()
		}
		if sends(p) {
			return untrusted()
		}
	}
	if len(p.Notes) > 0 {
		w.log.Debug("write normalised", "calendar", w.calID, "notes", strings.Join(p.Notes, "; "))
	}
	if !sends(p) && len(p.Personal) == 0 && p.Answer == nil {
		return st, p, nil
	}
	if err := l.sendable(pre); err != nil {
		return objectState{}, planned{}, err
	}
	if p.Created && st.hrefOf(in.UID) != name {
		if !validName(name) {
			return objectState{}, planned{}, refusal(refused(RefuseBadName, "the resource name cannot name an event"))
		}
		if p.needsLookup() {
			return st, p, nil
		}
		// On ctx, not pre: once the budget allowed the send, the alias must
		// be recorded.
		if err := l.recordAlias(ctx, w, name, in.UID, st); err != nil {
			return objectState{}, planned{}, err
		}
	}
	return st, p, nil
}

// recordAlias records name, the client's, as the new event uid's, st being its
// state. It comes before the write: a create that reaches Proton is then
// served at the client's name, whatever happens to the answer. A UID served at
// its alternative name because of the alias this create moves keeps that name
// (ruling M4-R41).
func (l *Local) recordAlias(ctx context.Context, w *write, name, uid string, st objectState) error {
	keep := st.displacedBy(uid, name)
	return l.onWriter(func(db *cache.Cache, _ *served) error {
		return l.cacheFail(db.PutAliasKeeping(ctx, w.calID, name, uid, keep))
	})
}

// planPut reads uid's object as the cache holds it, checks the name and the
// precondition against it, and plans in over it, with canonical as
// Defaults.Canonical.
func (l *Local) planPut(pre context.Context, w *write, name string, in ical.Incoming, cond Precondition, canonical func(string) string) (objectState, planned, error) {
	st, err := l.read(pre, w, in.UID, name)
	if err != nil {
		return objectState{}, planned{}, err
	}
	// One object per UID, one UID per name: the UID served at another
	// name, or the name serving another UID, is a conflict naming the
	// object that holds it. A name that only decodes as the canonical name
	// of a UID with no rows, or the alias of a deleted UID (ruling M4-R22),
	// is free.
	if href := st.hrefOf(in.UID); st.live && href != name {
		return objectState{}, planned{}, uidConflict(href)
	}
	if storedOtherwise(in.UID, name, st) {
		return objectState{}, planned{}, uidStoredOtherwise()
	}
	if st.nameUID != "" && st.nameUID != in.UID && st.nameLive && st.hrefOf(st.nameUID) == name {
		return objectState{}, planned{}, uidConflict(name)
	}
	// Another UID's alternative name is reserved for it (ruling M4-R38): an
	// alias there could later stand where that UID must be served.
	if alt, ok := uidOfAlternativeName(name); ok && alt != in.UID {
		return objectState{}, planned{}, refusal(refused(RefuseBadName, "the resource name is reserved for another event"))
	}
	// Read once: the plan is made under the switches the client's ETag was
	// checked with, even if one is flipped in between.
	answers, invites := l.switches(pre)
	unread, err := l.inviteUnsettled(w.calID, in.UID)
	if err != nil {
		return objectState{}, planned{}, err
	}
	etag, err := l.etagNow(w, st.group, answers, invites)
	if err != nil {
		return objectState{}, planned{}, err
	}
	condition := checkPrecondition(cond, st.live, etag)
	if condition != nil && !invites {
		return objectState{}, planned{}, condition
	}
	guests := false
	p, err := l.planWith(pre, w, in.UID, st.group, answers, invites, canonical, withoutJournal(unread, &in, &guests, func(g Group, d Defaults) (WritePlan, error) {
		return Plan(g, in, d)
	}))
	if guests {
		return objectState{}, planned{}, storeError(unread, l.keyFile())
	}
	if condition != nil && (err != nil || !p.repeats()) {
		if p.stale = err == nil && st.live && canonical == nil && len(p.Unresolved) > 0; !p.stale {
			return objectState{}, planned{}, condition
		}
	}
	if err != nil {
		return objectState{}, planned{}, err
	}
	w.journalUnread(unread)
	return st, p, nil
}

// repeats reports whether p is a meeting's save that Proton holds already: its
// guests were told, by the same client perhaps, which hung up during the emails
// and saves again under the ETag it knew. Its precondition no longer holds, but
// what it asks for is done (RFC 9110 §13.1.1 lets it succeed), and a failure
// would make it a conflict.
func (p WritePlan) repeats() bool {
	return p.Guests > 0 && len(p.Ops) == 0 && len(p.Personal) == 0 && p.Answer == nil && !p.needsLookup()
}

// repeatedSave answers a save whose first plan is stale, called with the
// calendar's lock released: nil when it repeats what Proton holds, one of its
// guests named under another spelling, once Proton said that they are one, else
// ErrPreconditionFailed. It sends and writes nothing.
func (l *Local) repeatedSave(ctx context.Context, calID, name string, in ical.Incoming, cond Precondition, first firstPlan) error {
	pre, cancel := l.preSendContext(ctx)
	defer cancel()
	var book guestBook
	var err error
	if book.canonical, _, err = l.canonicals(pre, first.w.account, first.Unresolved); err != nil {
		return l.unsent(ctx, pre, calID, err)
	}
	w, err := l.beginWrite(pre, calID)
	if err != nil {
		return l.unsent(ctx, pre, calID, err)
	}
	defer w.unlock()
	if w.account != first.w.account {
		return otherAccount()
	}
	_, p, err := l.preparePut(ctx, pre, w, name, in, cond, book.canon())
	switch {
	case err != nil:
		return l.unsent(ctx, pre, calID, err)
	case !p.repeats():
		return preconditionFailed()
	}
	return nil
}

// storedOtherwise reports the object at name whose cached UID, read as
// TEXT and unescaped, is the PUT's uid (itself unescaped, ical.Incoming)
// while the column differs: a row whose column holds an escaped form
// (`a\,b`, from a client whose parts do not unescape to Proton's column).
// It is the same object, never a conflict with itself, and pcb cannot
// rewrite it while its forms diverge (ErrUIDStoredOtherwise, 503). Proton
// itself stores a UID unescaped (live 2026-11-13, SPEC §5.3), so pcb's own
// writes never meet it.
func storedOtherwise(uid, name string, st objectState) bool {
	return st.nameUID != "" && st.nameUID != uid && st.nameLive && st.hrefOf(st.nameUID) == name &&
		ical.UnescapeText(st.nameUID) == uid
}

// DeleteObject implements API.
func (l *Local) DeleteObject(ctx context.Context, calID, name string, cond Precondition) error {
	_, err := l.deleteObject(ctx, calID, name, cond, decliningOf(ctx))
	return err
}

// deleteObject is DeleteObject, declining first an invitation that needs it,
// as d allows (declineAndDelete); told says its organizer was told.
func (l *Local) deleteObject(ctx context.Context, calID, name string, cond Precondition, d declining) (told bool, err error) {
	if l.closed.Load() {
		return false, errClosed()
	}
	if err := l.waitingErr(); err != nil {
		return false, err
	}
	if err := l.onWriter(func(*cache.Cache, *served) error { return nil }); err != nil {
		return false, err
	}
	// No check of the name: it is only looked up, any length (a served
	// name may be longer than an alias may).
	pre, cancel := l.preSendContext(ctx)
	defer cancel()
	w, err := l.beginWrite(pre, calID)
	if err != nil {
		return false, l.unsent(ctx, pre, calID, err)
	}
	defer w.unlock()
	uid, st, p, err := l.prepareDelete(pre, w, name, cond, nil)
	if err != nil {
		return false, l.unsent(ctx, pre, calID, err)
	}
	if p.needsLookup() {
		w.unlock() // as in PutObject
		_, err := l.invite(ctx, calID, name, uid, nil, cond, firstPlan{WritePlan: p.WritePlan, w: w, group: st.group})
		return false, err
	}
	if d != declineNever {
		a, _, err := l.declineOf(w, uid, st.group)
		switch {
		case err != nil:
			return false, err
		case a != nil && d == declineAsk:
			return false, preconditionFailed()
		case a != nil:
			w.unlock() // the answer waits for its turn, then takes the lock itself
			return l.declineAndDelete(ctx, calID, uid, name, *a)
		}
	}
	if err := l.execute(ctx, w, uid, st.group, p, true); err != nil {
		return false, err
	}
	l.forgetNotTold(ctx, w, uid, nil)
	if p.Untold != nil {
		cause, detail := "its parts are not proven to be the account's", untoldDetail
		if p.Untold.TooMany {
			cause, detail = "its dates, whose series is gone, would take too many emails", tooManyDetail
		}
		w.log.Warn("a meeting was deleted without telling its guests: "+cause, "calendar", calID)
		l.noteInvites(ctx, calID, l.inviteEntry(p.Untold.Title, store.ActivityGuestsNotTold, nil, detail))
	}
	return false, nil
}

// Why the guests of a deleted meeting were not told (WritePlan.Untold).
const (
	untoldDetail  = "deleted without an email: pcb could not check who its guests are"
	tooManyDetail = "deleted without an email: its series is gone, and telling the guests of each date would take more than six emails"
)

// prepareDelete is DeleteObject up to the Sync call, on pre (ctx with the
// pre-send budget): the UID name serves, its refresh, the checks and the
// plan, with canonical as Defaults.Canonical.
func (l *Local) prepareDelete(pre context.Context, w *write, name string, cond Precondition, canonical func(string) string) (string, objectState, planned, error) {
	named, err := l.read(pre, w, "", name)
	if err != nil {
		return "", objectState{}, planned{}, err
	}
	uid := named.nameUID
	if uid == "" || named.hrefOf(uid) != name {
		return "", objectState{}, planned{}, noSuchObject()
	}
	fresh, err := l.listRows(pre, w, uid)
	if err != nil {
		return "", objectState{}, planned{}, err
	}
	// No key-packet check: a delete encrypts nothing (ruling M4-R27).
	if err := l.storeRows(pre, w, uid, fresh); err != nil {
		return "", objectState{}, planned{}, err
	}
	st, err := l.read(pre, w, uid, name)
	if err != nil {
		return "", objectState{}, planned{}, err
	}
	if !st.live || st.hrefOf(uid) != name {
		return "", objectState{}, planned{}, noSuchObject()
	}
	answers, invites := l.switches(pre)
	unread, err := l.inviteUnsettled(w.calID, uid)
	if err != nil {
		return "", objectState{}, planned{}, err
	}
	etag, err := l.etagNow(w, st.group, answers, invites)
	if err != nil {
		return "", objectState{}, planned{}, err
	}
	if err := checkPrecondition(cond, true, etag); err != nil {
		return "", objectState{}, planned{}, err
	}
	guests := false
	p, err := l.planWith(pre, w, uid, st.group, answers, invites, canonical, withoutJournal(unread, nil, &guests, PlanDeleteTelling))
	if guests {
		return "", objectState{}, planned{}, storeError(unread, l.keyFile())
	}
	if err != nil {
		return "", objectState{}, planned{}, err
	}
	w.journalUnread(unread)
	if err := l.sendable(pre); err != nil {
		return "", objectState{}, planned{}, err
	}
	return uid, st, p, nil
}

// execute sends p in one Sync call, never sent again, reads uid's rows back
// and stores them, and says how it went; whole is a DELETE of the object.
//
//   - nil when the rows read back show every operation done (confirm),
//     whatever Proton answered (rulings M4-R31, M4-R34);
//   - after a refusal (an entry's code, or a whole call refused with a 4xx
//     that is not session-wide), and after a DELETE answered success: 412
//     when uid's rows changed since the plan (a concurrent edit), else a 403
//     RefuseProtonRefused for the refusal (M4-R34);
//   - else ErrWriteNotConfirmed (503) for a call that may have reached
//     Proton, and the unavailable error of its cause for one that did not
//     (503, Retry-After for a 429).
//
// A row the write created is pinned with the packets it sent, and a row
// read back under other packets than its pin or the sent ones is never
// confirmed (ruling M4-R36).
func (l *Local) execute(ctx context.Context, w *write, uid string, before cache.Group, p planned, whole bool) error {
	sendCtx, cancelSend := context.WithTimeout(ctx, sendBudget)
	res, syncErr, err := l.sendOnce(sendCtx, w, p)
	cancelSend()
	if err != nil {
		return err
	}
	var (
		entry   *events.EntryError
		ae      *api.Error
		applied []bool // per operation, whether it may have been applied; nil: unknown
	)
	for _, r := range res {
		if errors.As(r.Err, &entry) {
			break
		}
	}
	switch {
	case syncErr == nil:
		applied = make([]bool, len(p.Ops))
		for i, r := range res {
			applied[i] = r.Err == nil || errors.Is(r.Err, events.ErrAmbiguous)
		}
	case errors.Is(syncErr, events.ErrAmbiguous):
	case humanVerificationAsked(syncErr):
		// Asked before the call is processed, as a 429 is (ruling M4-R44):
		// nothing applied, and never a refusal.
		l.noteHuman(hvWrite)
		w.log.Warn("Proton asks for a human verification: a person must complete it in the Proton web app before pcb can write", "calendar", w.calID)
		return humanVerification()
	case errors.As(syncErr, &ae) && !api.SessionWide(ctx, syncErr):
		// Refused as a whole, before anything was applied.
		applied = make([]bool, len(p.Ops))
	case api.SessionWide(ctx, syncErr) || errors.Is(syncErr, api.ErrNotSent):
		return l.fail(syncErr)
	default:
		return planFault()
	}
	refusedErr := func() error {
		if entry != nil {
			w.log.Warn("Proton refused a write", "calendar", w.calID, "entry", entry.Index, "code", entry.Code)
			return protonRefused(0, entry.Code)
		}
		w.log.Warn("Proton refused a write", "calendar", w.calID, "status", ae.Status, "code", ae.Code)
		return protonRefused(ae.Status, ae.Code)
	}
	refused := entry != nil || ae != nil

	// The read-back runs even when the caller hung up meanwhile, and
	// whatever the cache does: the answer follows what Proton holds (ruling
	// M4-R43).
	backCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readBackTimeout)
	defer cancel()
	if err := l.pinAnswered(backCtx, w, p.Ops, res); err != nil {
		// The read-back below pins the rows it finds created when it
		// stores them; if that fails too, the next sync pass pins them at
		// first sight (ruling M4-R37's residual).
		w.log.Warn("the rows a write created could not be pinned before its read-back", "calendar", w.calID)
	}
	pins, err := l.pinned(backCtx, w, storedIDs(before))
	if err != nil {
		// Without the pins no update is confirmed (confirm fails closed);
		// a create still is.
		w.log.Warn("a write's pins could not be read for its read-back", "calendar", w.calID)
		pins = nil
	}
	rows, err := l.listRows(backCtx, w, uid)
	if err != nil {
		if ae != nil {
			return refusedErr() // nothing was applied
		}
		w.log.Warn("a write could not be read back", "calendar", w.calID)
		return notConfirmed()
	}
	var v verdict
	if err := l.withKeys(w, func(_ *calendar.Access, k GroupKeys) error {
		v = confirm(p.Ops, before, rows, pins, whole, k)
		return nil
	}); err != nil {
		// Nothing stored: without the keys the rows created cannot be
		// told apart, so they cannot be pinned with what was sent.
		return err
	}
	stored := l.fault("store")
	if stored == nil {
		stored = l.storeRowsPinned(backCtx, w, uid, rows, v.sent)
	} else {
		stored = l.cacheFail(stored)
	}
	switch {
	case v.packetRow != "":
		w.log.Warn("a write is not confirmed: a row came back under other key packets than pcb sent or pinned", "calendar", w.calID, "row", v.packetRow, "field", v.packetField)
		return notConfirmed()
	case v.ok:
		l.clearHuman(hvWrite)
		if stored != nil {
			// Proton holds the write: the answer says so (ruling M4-R43),
			// and the next sync pass stores the rows (and pins a row the
			// write created at first sight, ruling M4-R37's residual).
			w.log.Warn("a write landed but the cache could not store it; the next sync pass will", "calendar", w.calID)
		}
		w.unstored = stored != nil
		return nil
	case stored != nil:
		return stored
	case (refused || whole) && applied != nil && changedSince(before, p.Ops, applied, rows):
		w.log.Warn("a write met a concurrent change of its event", "calendar", w.calID, "refused", refused)
		return preconditionFailed()
	case refused:
		return refusedErr()
	}
	w.log.Warn("a write is not confirmed by the rows read back", "calendar", w.calID, "ambiguous", syncErr != nil)
	return notConfirmed()
}

// pinAnswered pins each row Proton answered as created with the packets
// sent (ruling M4-R37), before the read-back: a read-back that fails then
// leaves the next sync pass a pin to check, not a first sight to take.
func (l *Local) pinAnswered(ctx context.Context, w *write, ops []events.Op, res []events.Result) error {
	if err := l.fault("pin"); err != nil {
		return l.cacheFail(err)
	}
	pins := map[string]cache.Pin{}
	for i, r := range res {
		if r.Err == nil && r.Row != nil && r.Row.ID != "" && i < len(ops) && ops[i].Create != nil {
			pins[r.Row.ID] = cache.Pin{Shared: ops[i].Create.SharedKeyPacket, Calendar: ops[i].Create.CalendarKeyPacket}
		}
	}
	return l.onWriter(func(db *cache.Cache, _ *served) error {
		return l.cacheFail(db.PinRows(ctx, w.calID, pins))
	})
}

// fault is the failure a test injects at a write's cache step (stage "pin":
// pinAnswered, "store": the read-back's store), nil in production.
func (l *Local) fault(stage string) error {
	if l.writeFault == nil {
		return nil
	}
	return l.writeFault(stage)
}

// changedSince reports whether uid's rows read back show a change the
// write does not explain (ruling M4-R34): a row of before that no applied
// operation touched is gone or has another ETag, or more rows appeared than
// the applied creates made.
func changedSince(before cache.Group, ops []events.Op, applied []bool, rows []events.Row) bool {
	touched := map[string]bool{}
	creates := 0
	for i, op := range ops {
		switch {
		case !applied[i]:
		case op.Update != nil:
			touched[op.Update.ID] = true
		case op.Delete != nil:
			touched[op.Delete.ID] = true
		case op.Create != nil:
			creates++
		}
	}
	now := make(map[string]events.Row, len(rows))
	for _, r := range rows {
		now[r.ID] = r
	}
	old := make(map[string]bool, len(before.Rows))
	for _, b := range before.Rows {
		old[b.ID] = true
		if touched[b.ID] {
			continue
		}
		r, ok := now[b.ID]
		if !ok {
			return true
		}
		// By meaning, as the precondition compares: the cache keeps the
		// first spelling of a row whose ETag did not change.
		if tag, err := cache.ETag(r.Raw); err != nil || tag != b.ETag {
			return true
		}
	}
	added := 0
	for _, r := range rows {
		if !old[r.ID] {
			added++
		}
	}
	return added > creates
}

// sendOnce sends p's operations in one Sync call. syncErr is Sync's error;
// err is the service's when the call could not be made, or when the
// session had to be renewed after the call (a 401 is answered before any
// processing, ruling M4-R23): the call is never sent again.
func (l *Local) sendOnce(ctx context.Context, w *write, p planned) (res []events.Result, syncErr, err error) {
	sent := false
	err = l.withSession(ctx, func(ctx context.Context, c *api.Client, acc store.Account) error {
		switch {
		case acc.ID != w.account:
			return otherAccount()
		case sent:
			return blocked("the Proton session was renewed and the write was not sent again", "retry the change")
		}
		sent = true
		res, syncErr = events.Sync(ctx, c, w.calID, p.memberID, p.Ops)
		if errors.Is(syncErr, api.ErrSessionEnded) {
			return syncErr // withSession renews the session
		}
		return nil
	})
	return res, syncErr, err
}

// executePersonal writes an invitation's alarms (design §6.1): one PUT
// …/personal per row of writes, in order, each sent once and never again
// (a renewed session sends nothing more), then uid's rows read back and
// stored, as execute does, and says how it went:
//
//   - nil when the rows read back hold every write's Notifications, by
//     meaning, whatever Proton answered;
//   - a 403 RefuseProtonRefused when Proton refused one (a 4xx that is not
//     session-wide) and the rows do not hold them all;
//   - the unavailable error of its cause when nothing could have reached
//     Proton (the first PUT not sent, a 429, a session that ended);
//   - else ErrWriteNotConfirmed (503).
//
// No card part is sent, so no key packet is pinned: the rows keep theirs.
func (l *Local) executePersonal(ctx context.Context, w *write, uid string, writes []PersonalWrite) error {
	sendCtx, cancelSend := context.WithTimeout(ctx, sendBudget)
	done, sendErr, err := l.sendPersonal(sendCtx, w, writes)
	cancelSend()
	if err != nil {
		return err
	}
	var ae *api.Error
	refusal := false
	switch {
	case sendErr == nil, errors.Is(sendErr, events.ErrAmbiguous):
	case humanVerificationAsked(sendErr) && done == 0:
		l.noteHuman(hvWrite)
		w.log.Warn("Proton asks for a human verification: a person must complete it in the Proton web app before pcb can write", "calendar", w.calID)
		return humanVerification()
	case (api.SessionWide(ctx, sendErr) || errors.Is(sendErr, api.ErrNotSent)) && done == 0:
		return l.fail(sendErr)
	case errors.As(sendErr, &ae) && !api.SessionWide(ctx, sendErr):
		refusal = true
	}
	backCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readBackTimeout)
	defer cancel()
	rows, err := l.listRows(backCtx, w, uid)
	if err != nil {
		if refusal && done == 0 {
			w.log.Warn("Proton refused a write", "calendar", w.calID, "status", ae.Status, "code", ae.Code)
			return protonRefused(ae.Status, ae.Code) // nothing was applied
		}
		w.log.Warn("a write could not be read back", "calendar", w.calID)
		return notConfirmed()
	}
	stored := l.fault("store")
	if stored == nil {
		stored = l.storeRows(backCtx, w, uid, rows)
	} else {
		stored = l.cacheFail(stored)
	}
	switch {
	case personalHeld(writes, rows):
		l.clearHuman(hvWrite)
		if stored != nil {
			w.log.Warn("a write landed but the cache could not store it; the next sync pass will", "calendar", w.calID)
		}
		return nil
	case stored != nil:
		return stored
	case refusal:
		w.log.Warn("Proton refused a write", "calendar", w.calID, "status", ae.Status, "code", ae.Code)
		return protonRefused(ae.Status, ae.Code)
	}
	w.log.Warn("a write is not confirmed by the rows read back", "calendar", w.calID, "ambiguous", sendErr != nil)
	return notConfirmed()
}

// sendPersonal sends writes in order, stopping at the first error: done is
// how many Proton accepted, sendErr the error of the one that failed, err
// the service's when the calls could not be made, or when the session had
// to be renewed after one (never sent again, as sendOnce).
func (l *Local) sendPersonal(ctx context.Context, w *write, writes []PersonalWrite) (done int, sendErr, err error) {
	sent := false
	err = l.withSession(ctx, func(ctx context.Context, c *api.Client, acc store.Account) error {
		switch {
		case acc.ID != w.account:
			return otherAccount()
		case sent:
			return blocked("the Proton session was renewed and the write was not sent again", "retry the change")
		}
		sent = true
		for _, pw := range writes {
			if pw.Defaults {
				sendErr = events.PutPersonalDefaults(ctx, c, w.calID, pw.EventID, pw.Color)
			} else {
				sendErr = events.PutPersonal(ctx, c, w.calID, pw.EventID, pw.Notifications, pw.Color)
			}
			if sendErr != nil {
				if errors.Is(sendErr, api.ErrSessionEnded) {
					return sendErr // withSession renews the session
				}
				return nil
			}
			done++
		}
		return nil
	})
	return done, sendErr, err
}

// personalHeld reports whether rows, read back, hold every write's
// Notifications, compared by meaning (normalNotifications).
func personalHeld(writes []PersonalWrite, rows []events.Row) bool {
	byID := make(map[string]events.Row, len(rows))
	for _, r := range rows {
		byID[r.ID] = r
	}
	for _, pw := range writes {
		r, ok := byID[pw.EventID]
		if !ok {
			return false
		}
		var f struct{ Notifications json.RawMessage }
		if json.Unmarshal(r.Raw, &f) != nil {
			return false
		}
		want, ok1 := normalNotifications(pw.notifications())
		got, ok2 := normalNotifications(f.Notifications)
		if !ok1 || !ok2 || want != got {
			return false
		}
	}
	return true
}

// rowFields are the row fields confirm compares.
type rowFields struct {
	Notifications json.RawMessage
	Color         *string
	Attendees     []struct {
		Token  string
		Status int
	}
}

// normalNotifications is a Notifications value, null or a list, in a form
// that compares by meaning (order aside); ok false when it does not decode.
func normalNotifications(raw []byte) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return "null", true
	}
	var list []ical.Notification
	if err := json.Unmarshal(raw, &list); err != nil {
		return "", false
	}
	keys := make([]string, len(list))
	for i, n := range list {
		keys[i] = fmt.Sprint(n.Type) + "\x00" + n.Trigger
	}
	slices.Sort(keys)
	return "[" + strings.Join(keys, "\x01") + "]", true
}

// fieldsHold reports whether a listed row's fields hold what body sent:
// the attendees' tokens and statuses, the notifications (when sent) and
// the colour (when one is).
func fieldsHold(raw json.RawMessage, body events.Body) bool {
	var s rowFields
	if json.Unmarshal(raw, &s) != nil {
		return false
	}
	got := make([]string, len(s.Attendees))
	for i, a := range s.Attendees {
		got[i] = fmt.Sprint(a.Status) + "\x00" + a.Token
	}
	want := make([]string, len(body.Attendees))
	for i, a := range body.Attendees {
		want[i] = fmt.Sprint(a.Status) + "\x00" + a.Token
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		return false
	}
	if !body.Notifications.IsZero() {
		sent, _ := body.Notifications.MarshalJSON()
		want, ok1 := normalNotifications(sent)
		got, ok2 := normalNotifications(s.Notifications)
		if !ok1 || !ok2 || want != got {
			return false
		}
	}
	// Null keeps the row's colour on an update and is the calendar's on a
	// create: only a colour sent is checked.
	if sent, _ := body.Color.MarshalJSON(); !body.Color.IsZero() && string(sent) != "null" {
		var c string
		if json.Unmarshal(sent, &c) != nil || s.Color == nil || !strings.EqualFold(*s.Color, c) {
			return false
		}
	}
	return true
}

// plaintexts are an opened event's parts, kind and text, sorted; the
// personal part is left out (never written).
func plaintexts(ev cards.Event) []string {
	var out []string
	for _, p := range ev.Parts {
		if p.Kind != cards.Personal {
			out = append(out, fmt.Sprint(int(p.Kind))+"\x00"+string(p.Text))
		}
	}
	slices.Sort(out)
	return out
}

// partsHold reports whether a listed row holds the parts body sent, by
// meaning (ruling M4-R32): the row opens with the calendar's keys, every
// part of it is ours or a declared trusted member's (issue #188) and
// verifies, and its plaintext per part is the plaintext sent, whatever
// armour or base64 spelling Proton serves. The sent parts open with packets:
// the ones a create sent, an updated row's pin (ruling M4-R36).
func partsHold(row events.Row, body events.Body, packets cache.Pin, k GroupKeys) bool {
	got, err := cards.Open(row.Raw, k.Calendar, k.Addresses, k.Own, k.Trusted)
	if err != nil {
		return false
	}
	for _, p := range got.Parts {
		if p.Kind != cards.Personal && ((!p.Own && !p.Trusted) || !p.Verified) {
			return false
		}
	}
	sentRaw, err := json.Marshal(map[string]any{
		"ID": "sent", "UID": row.UID, "SharedKeyPacket": packets.Shared, "CalendarKeyPacket": packets.Calendar,
		"SharedEvents": body.SharedEventContent, "CalendarEvents": body.CalendarEventContent, "AttendeesEvents": body.AttendeesEventContent,
	})
	if err != nil {
		return false
	}
	sent, err := cards.Open(sentRaw, k.Calendar, nil, nil, nil)
	if err != nil {
		return false
	}
	return slices.Equal(plaintexts(got), plaintexts(sent))
}

// holds reports whether row, as listed, holds body, its sent parts opened
// with packets: its parts (partsHold) and its fields (fieldsHold).
func holds(row events.Row, body events.Body, packets cache.Pin, k GroupKeys) bool {
	return fieldsHold(row.Raw, body) && partsHold(row, body, packets, k)
}

// verdict is what the rows read back say of a write.
type verdict struct {
	// ok: every operation is done.
	ok bool
	// sent: the rows the write created, by ID, with the packets sent: their
	// pins (ruling M4-R36).
	sent map[string]cache.Pin
	// packetRow, packetField: a row the write created or updated that came
	// back under another key packet than the one sent or pinned.
	packetRow, packetField string
}

// confirm reads rows, uid's rows read back after the write, against ops:
// a deleted row gone; an updated row under its pin's packets (pins: the
// pins of before's rows) holding what was sent; a created row (one that was
// not in before) holding what was sent, under the packets sent; each row
// standing for one operation; and for a DELETE of the object (whole), no
// row left.
func confirm(ops []events.Op, before cache.Group, rows []events.Row, pins map[string]cache.Pin, whole bool, k GroupKeys) verdict {
	v := verdict{ok: true, sent: map[string]cache.Pin{}}
	old := make(map[string]bool, len(before.Rows))
	for _, r := range before.Rows {
		old[r.ID] = true
	}
	byID := make(map[string]events.Row, len(rows))
	for _, r := range rows {
		byID[r.ID] = r
	}
	used := map[string]bool{}
	packets := func(id string, want cache.Pin, r events.Row) {
		if f := packetDiff(want, cache.PinOf(r.Raw)); f != "" {
			v.ok = false
			if v.packetRow == "" {
				v.packetRow, v.packetField = id, f
			}
		}
	}
	for _, op := range ops {
		switch {
		case op.Delete != nil:
			if _, ok := byID[op.Delete.ID]; ok {
				v.ok = false
			}
		case op.Update != nil:
			r, ok := byID[op.Update.ID]
			pin, pinned := pins[op.Update.ID]
			if !ok || used[r.ID] || !pinned {
				v.ok = false
				continue
			}
			used[r.ID] = true
			packets(r.ID, pin, r)
			if !holds(r, op.Update.Body, pin, k) {
				v.ok = false
			}
		case op.Create != nil:
			// The row is the create's by its signed content alone (ruling
			// M4-R37): its unsigned fields decide only whether the write
			// is confirmed, so a server changing one cannot make the row
			// a stranger, pinned from its echo.
			sent := cache.Pin{Shared: op.Create.SharedKeyPacket, Calendar: op.Create.CalendarKeyPacket}
			i := slices.IndexFunc(rows, func(r events.Row) bool { return !old[r.ID] && !used[r.ID] && partsHold(r, *op.Create, sent, k) })
			if i < 0 {
				v.ok = false
				continue
			}
			r := rows[i]
			used[r.ID] = true
			v.sent[r.ID] = sent
			packets(r.ID, sent, r)
			if !fieldsHold(r.Raw, *op.Create) {
				v.ok = false
			}
		}
	}
	if whole && len(rows) > 0 {
		v.ok = false
	}
	return v
}
