package service

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// The agenda (M8, design §5.6) is the per-account API the MCP tools call:
// occurrences over a range, one event in full, free/busy, and edits as
// patches of the stored iCalendar. It reads what the CalDAV read API reads
// (ObjectsByUID: the cache, rendered objects kept by ETag) and writes
// through PutObject and DeleteObject, so every M4 rule holds and writes run
// only during Serve.

// The iCalendar types the agenda speaks, named here so its callers (the MCP
// adapter) need not import internal/ical.
type (
	EventFields = ical.Fields
	EventData   = ical.EventData
	EventTime   = ical.Time
	EventPerson = ical.Person
	EventAlarm  = ical.Alarm
	EditScope   = ical.Scope
	Occurrence  = ical.Occurrence
)

// MaxAlarmMinutes is the most minutes before the start an alarm may be.
const MaxAlarmMinutes = ical.MaxAlarmMinutes

// ResolveWall is the instant of the wall clock w (its fields read as a local
// time of loc) by the codec's rule, ical.ResolveWall: the first of two in a
// DST overlap, the offset before a gap. The adapter reads the times it is
// given with it, so what it stores is what the codec reads back.
func ResolveWall(w time.Time, loc *time.Location) time.Time { return ical.ResolveWall(w, loc) }

// The edit scopes: the series (its master) or one occurrence.
const (
	ScopeSeries     = ical.ScopeSeries
	ScopeOccurrence = ical.ScopeOccurrence
)

// The agenda's limits (design §5.6, §5.7).
const (
	MaxAgendaRange       = 366 * 24 * time.Hour // the longest range of one call
	DefaultAgendaLimit   = 100                  // occurrences per page when Limit is 0
	MaxAgendaLimit       = 500                  // the largest Limit
	MaxSeriesOccurrences = 1000                 // occurrences of one series per call
	renderBudget         = 2000                 // objects one call may render
)

// zoneSlack widens the cache's plaintext times, which pick the objects to
// render: an all-day or floating time is read in the request's zone, at
// most 14 hours from the UTC instant the row holds.
const zoneSlack = int64(24 * 3600)

// EventRef names an event, or one occurrence of it: RecurrenceID is in the
// form of the series' DTSTART (a date for an all-day series, the wall
// clock with Floating for a floating one, the instant otherwise), so it
// stays valid whatever zone a later call reads in.
type EventRef struct {
	CalendarID, UID string
	RecurrenceID    *EventTime
}

// OccurrencesRequest asks for the occurrences overlapping [From, To).
// Calendars are IDs, empty for every synced calendar. Loc reads all-day
// and floating times (nil: UTC). Text keeps the occurrences whose summary,
// location or description contains it, case-insensitively ("": all).
// Limit is the page size (0: DefaultAgendaLimit, at most MaxAgendaLimit);
// Cursor is a page's Next.
type OccurrencesRequest struct {
	Calendars []string
	From, To  time.Time
	Loc       *time.Location
	Text      string
	// Invitations keeps invitations only: InvitationsAll (any), or
	// InvitationsUnanswered (those the account has not answered and the
	// organizer has not cancelled). "": every event.
	Invitations string
	Limit       int
	Cursor      string
}

// The values of OccurrencesRequest.Invitations.
const (
	InvitationsAll        = "all"
	InvitationsUnanswered = "unanswered"
)

// The values of InvitationInfo.Answer.
const (
	AnswerNeedsAction = "needs-action"
	AnswerAccepted    = "accepted"
	AnswerTentative   = "tentative"
	AnswerDeclined    = "declined"
)

// InvitationInfo says an event is someone else's invitation (invitedBy:
// its ORGANIZER is set and is not one of the account's addresses, and it
// has an ATTENDEE). Answer is the account's own answer (accountAnswer, one
// of the Answer values). Cancelled: its own STATUS is CANCELLED, as Busy
// reads it.
type InvitationInfo struct {
	Organizer string `json:"organizer"`
	Answer    string `json:"answer"`
	Cancelled bool   `json:"cancelled,omitempty"`
	// SeriesCancelled: the organizer cancelled the whole series (or the single
	// event), so that no answer is taken, be this date left live.
	SeriesCancelled bool `json:"series_cancelled,omitempty"`
}

// Unanswered reports whether the invitation waits for the account's answer,
// which a cancelled one does not.
func (i InvitationInfo) Unanswered() bool {
	return i.Answer == AnswerNeedsAction && !i.Cancelled && !i.SeriesCancelled
}

// invitationOf judges src (a component of data, its master) as an
// invitation by invitedBy; nil when it is not. An occurrence overridden
// without an ORGANIZER or ATTENDEEs of its own keeps the series'.
func invitationOf(src, data EventData, own func(string) bool) *InvitationInfo {
	organizer := src.Organizer
	if organizer == nil {
		organizer = data.Organizer
	}
	if organizer == nil {
		return nil
	}
	email, ok := invitedBy(organizer.Email, len(attendeesOf(src, data)) > 0, own)
	if !ok {
		return nil
	}
	return &InvitationInfo{Organizer: email, Answer: accountAnswer(src, data, own),
		Cancelled: src.Status == "CANCELLED", SeriesCancelled: data.Status == "CANCELLED"}
}

// attendeesOf is src's ATTENDEEs, data's (its series') when it has none.
func attendeesOf(src, data EventData) []EventPerson {
	if len(src.Attendees) > 0 {
		return src.Attendees
	}
	return data.Attendees
}

// accountAnswer is the account's own answer to src (a component of data,
// its master; an occurrence overridden without ATTENDEEs of its own keeps
// the series'): the PARTSTAT of the first ATTENDEE line of one of its
// addresses that holds an answer (ACCEPTED, TENTATIVE or DECLINED; any
// other, NEEDS-ACTION or none included, is none), else AnswerNeedsAction.
// The view's answer and the decline that frees the time (declinedByAccount)
// both read it, so they never disagree when the account has two lines.
func accountAnswer(src, data EventData, own func(string) bool) string {
	for _, a := range attendeesOf(src, data) {
		if a.Email == "" || !own(a.Email) {
			continue
		}
		if v := strings.ToLower(a.Status); v == AnswerAccepted || v == AnswerTentative || v == AnswerDeclined {
			return v
		}
	}
	return AnswerNeedsAction
}

// AgendaOccurrence is one occurrence with what a list shows of it. Summary,
// Location, Description, ExternalOrganizer and Busy are the occurrence's
// own (an override's when it is one). ExternalOrganizer: its ORGANIZER is not one
// of the account's addresses. Busy: TRANSP is not TRANSPARENT, STATUS is
// not CANCELLED and the account itself has not declined it (its answer,
// accountAnswer, is declined).
type AgendaOccurrence struct {
	Ref               EventRef
	ETag              string
	Occurrence        Occurrence
	Summary, Location string
	Description       string
	CalendarType      string
	ExternalOrganizer bool
	// Invitation: set when the event is someone else's invitation.
	Invitation *InvitationInfo
	Busy       bool
}

// OccurrencePage is a page of occurrences sorted by start (then calendar,
// UID and recurrence ID). Truncated: more follow, from the cursor Next.
// Skipped counts the events of the range that cannot be read (an unknown
// TZID, a recurrence outside Proton's set, a stored object that does not
// parse): they are left out, never failing the page (ruling R9).
type OccurrencePage struct {
	Items     []AgendaOccurrence
	Truncated bool
	Next      string
	Skipped   int
	// skipped names those events (calendar and UID), so that FreeBusy counts
	// one that every page skips only once.
	skipped []string
}

// EventDetail is one event in full: Data is the whole object (master and
// overrides). ReadOnly follows the calendar's write gate.
// ExternalOrganizer: its ORGANIZER is not one of the account's addresses,
// judged as AgendaOccurrence's.
type EventDetail struct {
	Ref               EventRef
	ETag              string
	CalendarType      string
	ReadOnly          bool
	ExternalOrganizer bool
	// Invitation: set when the event is someone else's invitation, judged
	// on the series (or the single event).
	Invitation *InvitationInfo
	Data       EventData
	// Own tells the account's addresses; Busy and InvitationFor judge
	// with it (nil: none is the account's).
	Own func(string) bool
}

// Busy reports whether one component of the event (Data or one of its
// overrides) blocks the account's time, as AgendaOccurrence.Busy does.
func (d EventDetail) Busy(c EventData) bool {
	return c.Transp != "TRANSPARENT" && c.Status != "CANCELLED" && (d.Own == nil || !declinedByAccount(c, d.Data, d.Own))
}

// InvitationFor is c's (Data or one of its overrides) invitation, judged as
// AgendaOccurrence's: an override may carry its own answer.
func (d EventDetail) InvitationFor(c EventData) *InvitationInfo {
	if d.Own == nil {
		return nil
	}
	return invitationOf(c, d.Data, d.Own)
}

// UpdateResult is an update's outcome: the new ETag, or with a dry run the
// unchanged ETag and the object before and after the change.
type UpdateResult struct {
	ETag          string
	Before, After EventData
	// Dropped (a dry run only) counts the occurrences starting after now
	// that the change removes from the series, DroppedUnknown when they
	// cannot be counted (see droppedOccurrences).
	Dropped int
}

// Agenda is the per-account API of the MCP tools. Errors are
// *exitcode.Error: a stale ETag has cause ErrPreconditionFailed (nothing is
// written); a change pcb refuses (the codec's or the write path's) is a
// MustAct whose cause is a *WriteRefusal naming its code; a range over
// MaxAgendaRange, a Limit over MaxAgendaLimit or a bad cursor is Usage.
type Agenda interface {
	// Occurrences returns a page of the occurrences overlapping the range.
	// A page may hold fewer than Limit and still be Truncated when the
	// call's render budget (2000 objects) ran out.
	Occurrences(ctx context.Context, req OccurrencesRequest) (OccurrencePage, error)
	// Event returns the event ref names (its whole object, whatever
	// ref.RecurrenceID says); one that cannot be read is a MustAct naming
	// why.
	Event(ctx context.Context, ref EventRef) (EventDetail, error)
	// FreeBusy returns every busy occurrence of the range (Text, Limit and
	// Cursor are ignored), read as Occurrences reads them, and how many
	// events of the range it skipped (OccurrencePage.Skipped summed over
	// its pages, each counted once): their times are unknown, so they may be
	// busy (ruling R13).
	FreeBusy(ctx context.Context, req OccurrencesRequest) ([]Occurrence, int, error)
	// CreateEvent creates an event with a new UID in calendar calID and
	// returns its ref and ETag ("" when it could not be read back).
	CreateEvent(ctx context.Context, calID string, f EventFields) (EventRef, string, error)
	// UpdateEvent applies f to the event (scope series) or to the
	// occurrence ref.RecurrenceID names (scope occurrence), if its ETag is
	// still etag. dryRun writes nothing and returns the before and after,
	// and how many occurrences after now the change removes (Dropped).
	UpdateEvent(ctx context.Context, ref EventRef, etag string, scope EditScope, f EventFields, dryRun bool) (UpdateResult, error)
	// DeleteEvent deletes the event (scope series) or the occurrence
	// ref.RecurrenceID names (scope occurrence: an EXDATE), if its ETag is
	// still etag. An invitation may have to be declined first
	// (PreviewDelete): decline says the person agreed to that email; without
	// it such a delete is ErrPreconditionFailed, and nothing is done. A
	// decline that fails is a refusal of RespondInvitation's, the event kept;
	// ErrDeclinedNotDeleted is a delete that failed after it. told: the
	// organizer was told.
	DeleteEvent(ctx context.Context, ref EventRef, etag string, scope EditScope, decline bool) (told bool, err error)
	// PreviewDelete says whom deleting the event ref names (its whole
	// object) tells, on the rows pcb holds; it writes nothing.
	PreviewDelete(ctx context.Context, ref EventRef) (DeletePreview, error)
	// PreviewRespond plans the account's answer to the invitation ref names
	// (its series: an occurrence is RefuseInvitationOccurrence) as
	// RespondInvitation would, and sends nothing: what the person is asked
	// to confirm. Its refusals are RespondInvitation's.
	PreviewRespond(ctx context.Context, ref EventRef, answer InvitationAnswer) (RespondPreview, error)
	// RespondInvitation answers the invitation ref names, as a calendar
	// app's answer does (design §6.3): the REPLY, with comment as its
	// COMMENT, then the account's status and the master row's alarms by
	// Proton's rule. An answer that fails is a *WriteRefusal of the
	// answers' (RefuseReplyNotSent, RefuseReplyOutcomeUnknown,
	// RefuseTooManyAnswers, RefuseAnswerInFlight). etag, when not empty, is
	// the ETag the person was asked on (RespondPreview.ETag): an object
	// that changed since is ErrPreconditionFailed, nothing sent.
	RespondInvitation(ctx context.Context, ref EventRef, answer InvitationAnswer, etag, comment string) (RespondResult, error)
}

var _ Agenda = (*Local)(nil)

// agendaKey orders occurrences: start, calendar, UID, recurrence ID (none
// first). Times are Unix seconds (iCalendar times are whole seconds). A
// cursor is the key of the last occurrence returned, or a key with an empty
// calendar standing before every occurrence starting at Start.
type agendaKey struct {
	Start int64  `json:"s"`
	Cal   string `json:"c,omitempty"`
	UID   string `json:"u,omitempty"`
	RID   *int64 `json:"r,omitempty"`
}

func (k agendaKey) compare(o agendaKey) int {
	if c := cmp.Compare(k.Start, o.Start); c != 0 {
		return c
	}
	if c := cmp.Compare(k.Cal, o.Cal); c != 0 {
		return c
	}
	if c := cmp.Compare(k.UID, o.UID); c != 0 {
		return c
	}
	switch {
	case k.RID == nil && o.RID == nil:
		return 0
	case k.RID == nil:
		return -1
	case o.RID == nil:
		return 1
	}
	return cmp.Compare(*k.RID, *o.RID)
}

// Cursor is the cursor that resumes right after o, for the request whose
// page held it: a caller merging several pages may stop in the middle of
// one.
func (o AgendaOccurrence) Cursor() string { return keyOf(o).cursor() }

func keyOf(o AgendaOccurrence) agendaKey {
	k := agendaKey{Start: o.Occurrence.Start.Unix(), Cal: o.Ref.CalendarID, UID: o.Ref.UID}
	if o.Occurrence.RecurrenceID != nil {
		rid := o.Occurrence.RecurrenceID.Unix()
		k.RID = &rid
	}
	return k
}

func (k agendaKey) cursor() string {
	b, _ := json.Marshal(k)
	return base64.RawURLEncoding.EncodeToString(b)
}

func parseCursor(s string) (agendaKey, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	var k agendaKey
	if err == nil {
		dec := json.NewDecoder(strings.NewReader(string(b)))
		dec.DisallowUnknownFields()
		err = dec.Decode(&k)
	}
	if err != nil {
		return agendaKey{}, usage("the cursor is not one this agenda returned", "start again without a cursor")
	}
	return k, nil
}

// agendaQuery is a checked OccurrencesRequest: from is the request's From,
// or the cursor's start when later (nothing before it is returned).
type agendaQuery struct {
	from, to time.Time
	loc      *time.Location
	limit    int
	after    *agendaKey
}

func readQuery(req OccurrencesRequest) (agendaQuery, error) {
	q := agendaQuery{from: req.From, to: req.To, loc: req.Loc, limit: req.Limit}
	switch {
	case req.From.IsZero() || req.To.IsZero():
		return q, usage("the range needs a start and an end", "give both bounds")
	case !req.To.After(req.From):
		return q, usage("the range ends before it starts", "give an end after the start")
	case req.To.Sub(req.From) > MaxAgendaRange:
		return q, usage("the range is longer than 366 days", "ask for at most 366 days at a time")
	case req.Limit < 0 || req.Limit > MaxAgendaLimit:
		return q, usage(fmt.Sprintf("the limit must be between 1 and %d", MaxAgendaLimit), "ask for fewer occurrences per page")
	}
	if q.limit == 0 {
		q.limit = DefaultAgendaLimit
	}
	if q.loc == nil {
		q.loc = time.UTC
	}
	if req.Cursor != "" {
		k, err := parseCursor(req.Cursor)
		if err != nil {
			return q, err
		}
		q.after = &k
		if at := time.Unix(k.Start, 0); at.After(q.from) {
			q.from = at
		}
	}
	return q, nil
}

// candidate is an object that may have occurrences in the range: low is a
// lower bound of the starts of those the page may return.
type candidate struct {
	cal, uid string
	low      int64
}

// keepFunc decides whether an occurrence is returned, from its list view
// and the component it comes from.
type keepFunc func(o *AgendaOccurrence, src *EventData) bool

// Occurrences implements Agenda.
func (l *Local) Occurrences(ctx context.Context, req OccurrencesRequest) (OccurrencePage, error) {
	text := strings.ToLower(req.Text)
	switch req.Invitations {
	case "", InvitationsAll, InvitationsUnanswered:
	default:
		return OccurrencePage{}, fmt.Errorf("invitations is %q: want %q or %q", req.Invitations, InvitationsAll, InvitationsUnanswered)
	}
	return l.occurrences(ctx, req, func(o *AgendaOccurrence, src *EventData) bool {
		switch {
		case req.Invitations != "" && o.Invitation == nil,
			req.Invitations == InvitationsUnanswered && !o.Invitation.Unanswered():
			return false
		}
		return text == "" || strings.Contains(strings.ToLower(src.Summary), text) ||
			strings.Contains(strings.ToLower(src.Location), text) || strings.Contains(strings.ToLower(src.Description), text)
	})
}

// FreeBusy implements Agenda: the busy occurrences of every page.
func (l *Local) FreeBusy(ctx context.Context, req OccurrencesRequest) ([]Occurrence, int, error) {
	req.Text, req.Invitations, req.Cursor, req.Limit = "", "", "", MaxAgendaLimit
	out := []Occurrence{}
	skipped := map[string]bool{} // an unreadable series is a candidate on every page
	for {
		p, err := l.occurrences(ctx, req, func(o *AgendaOccurrence, _ *EventData) bool { return o.Busy })
		if err != nil {
			return nil, 0, err
		}
		for _, k := range p.skipped {
			skipped[k] = true
		}
		for _, it := range p.Items {
			out = append(out, it.Occurrence)
		}
		if !p.Truncated {
			return out, len(skipped), nil
		}
		req.Cursor = p.Next
	}
}

// occurrences is one page of the occurrences keep returns. It picks the
// objects to render from the cache's plaintext times (candidates), renders
// at most the budget of them in order of their earliest possible start, and
// expands each. A page cut by the budget, or by a series' cap, stops before
// the first start it cannot vouch for, and its cursor resumes there.
func (l *Local) occurrences(ctx context.Context, req OccurrencesRequest, keep keepFunc) (OccurrencePage, error) {
	if l.closed.Load() {
		return OccurrencePage{}, errClosed()
	}
	q, err := readQuery(req)
	if err != nil {
		return OccurrencePage{}, err
	}
	page := OccurrencePage{Items: []AgendaOccurrence{}}
	if !q.from.Before(q.to) {
		return page, nil
	}
	cands, types, err := l.candidates(ctx, req.Calendars, q)
	if err != nil {
		return OccurrencePage{}, err
	}
	budget := renderBudget
	if l.agendaBudget > 0 {
		budget = l.agendaBudget
	}
	cutoff := int64(math.MaxInt64) // no occurrence starting at or after it is returned
	if len(cands) > budget {
		cutoff = cands[budget].low
		cands = cands[:budget]
	}
	var order []string
	byCal := map[string][]string{}
	for _, c := range cands {
		if byCal[c.cal] == nil {
			order = append(order, c.cal)
		}
		byCal[c.cal] = append(byCal[c.cal], c.uid)
	}
	rendered := map[string][]Object{}
	for _, cal := range order {
		objs, err := l.ObjectsByUID(ctx, cal, byCal[cal])
		if err != nil {
			return OccurrencePage{}, err
		}
		rendered[cal] = objs
	}
	account := l.ownAddresses() // once: it reads state.json
	var items []AgendaOccurrence
	for _, cal := range order {
		for _, obj := range rendered[cal] {
			if obj.Missing {
				continue
			}
			got, last, err := expandObject(cal, types[cal], obj, q, l.ownWith(account, obj.UID))
			if err != nil {
				page.Skipped++
				page.skipped = append(page.skipped, cal+"\x00"+obj.UID)
				l.log().Warn("the agenda skipped an event it cannot read", "calendar", cal, "uid", obj.UID, "reason", refusalOf(err).Code)
				continue
			}
			if last != nil {
				cutoff = min(cutoff, *last)
			}
			for i := range got {
				d := &got[i]
				if q.after != nil && keyOf(d.AgendaOccurrence).compare(*q.after) <= 0 {
					continue
				}
				if keep(&d.AgendaOccurrence, &d.src) {
					items = append(items, d.AgendaOccurrence)
				}
			}
		}
	}
	items = slices.DeleteFunc(items, func(o AgendaOccurrence) bool { return o.Occurrence.Start.Unix() >= cutoff })
	slices.SortFunc(items, func(a, b AgendaOccurrence) int { return keyOf(a).compare(keyOf(b)) })
	switch {
	case len(items) > q.limit:
		page.Items, page.Truncated, page.Next = items[:q.limit], true, keyOf(items[q.limit-1]).cursor()
	case cutoff != math.MaxInt64:
		if cutoff <= q.from.Unix() {
			return OccurrencePage{}, usage(fmt.Sprintf("more than %d events may start before %s in these calendars", budget, q.from.UTC().Format(time.RFC3339)),
				"ask for fewer calendars")
		}
		page.Items, page.Truncated, page.Next = items, true, agendaKey{Start: cutoff}.cursor()
	default:
		page.Items = append(page.Items, items...)
	}
	return page, nil
}

// candidates lists the objects of the chosen calendars that may have an
// occurrence in the query's range, sorted by low (then calendar and UID),
// and each calendar's type. A recurring master is one whatever its start
// before the range's end; any other row when its times, widened by
// zoneSlack, overlap the range.
func (l *Local) candidates(ctx context.Context, calendars []string, q agendaQuery) ([]candidate, map[string]string, error) {
	var out []candidate
	types := map[string]string{}
	err := l.withCache(func(db *cache.Cache) error {
		cals, err := db.Calendars(ctx)
		if err != nil {
			return l.fail(cacheError(err))
		}
		if len(cals) == 0 {
			return l.notSynced()
		}
		var chosen []cache.Calendar
		if len(calendars) == 0 {
			for _, c := range cals {
				if !c.SyncedAt.IsZero() {
					chosen = append(chosen, c)
				}
			}
		}
		for _, id := range calendars {
			if _, dup := types[id]; dup {
				continue
			}
			c, err := l.syncedCalendar(ctx, db, id)
			if err != nil {
				return l.fail(err)
			}
			types[id] = c.Type
			chosen = append(chosen, c)
		}
		lo, hi := q.from.Unix()-zoneSlack, q.to.Unix()+zoneSlack
		for _, c := range chosen {
			types[c.ID] = c.Type
			rows, err := db.Events(ctx, c.ID)
			if err != nil {
				return l.fail(cacheError(err))
			}
			low, wanted := map[string]int64{}, map[string]bool{}
			for _, r := range rows {
				if r.UID == "" {
					continue
				}
				end := r.End
				if r.FullDay {
					end = allDayEnd(r)
				}
				master := r.RecurrenceID == nil && r.RRule != ""
				if r.Start < hi && (master || end > lo || r.Start >= lo) {
					wanted[r.UID] = true
				}
				if v, ok := low[r.UID]; !ok || r.Start-zoneSlack < v {
					low[r.UID] = r.Start - zoneSlack
				}
			}
			for uid := range wanted {
				v := low[uid]
				if q.after != nil {
					// Past page 1, nothing before the cursor's start is
					// returned: an earlier bound would only cut pages short.
					v = max(v, q.from.Unix())
				}
				out = append(out, candidate{cal: c.ID, uid: uid, low: v})
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	slices.SortFunc(out, func(a, b candidate) int {
		return cmp.Or(cmp.Compare(a.low, b.low), cmp.Compare(a.cal, b.cal), cmp.Compare(a.uid, b.uid))
	})
	return out, types, nil
}

// Addresses is the account's enabled addresses, by Order (the primary
// first), from the unlocked keys, then the aliases of the events pcb added for
// them while the aliases switch is on (the records that are not deleted). It
// loads the account's keys when they are not loaded yet, as a calendar read
// does (ensureAccountKeys), even while no calendar has synced.
func (l *Local) Addresses(ctx context.Context) ([]string, error) {
	if _, err := l.ensureAccountKeys(ctx, false); err != nil {
		return nil, err
	}
	l.r.kmu.RLock()
	if l.r.ks == nil {
		l.r.kmu.RUnlock()
		return nil, errKeysDropped()
	}
	out := enabledAddresses(l.r.ks.u.Addresses)
	l.r.kmu.RUnlock()
	// The aliases of the events pcb added for them, so that a client
	// recognises the person among the guests (design §6).
	for _, alias := range l.aliasAddresses() {
		if !slices.ContainsFunc(out, func(a string) bool { return strings.EqualFold(a, alias) }) {
			out = append(out, alias)
		}
	}
	return out, nil
}

// enabledAddresses is the emails of the enabled addresses of addrs, by Order.
func enabledAddresses(addrs []gpa.Address) []string {
	sorted := slices.SortedStableFunc(slices.Values(addrs), func(a, b gpa.Address) int { return cmp.Compare(a.Order, b.Order) })
	out := []string{}
	for _, a := range sorted {
		if a.Status == gpa.AddressStatusEnabled {
			out = append(out, a.Email)
		}
	}
	return out
}

// ownAddresses reports whether an address is the account's: one of its
// unlocked address keys, or the address it logged in with.
func (l *Local) ownAddresses() func(string) bool {
	own := map[string]bool{}
	l.r.kmu.RLock()
	if ks := l.r.ks; ks != nil {
		for email := range ks.own {
			own[email] = true
		}
	}
	l.r.kmu.RUnlock()
	if st, err := store.LoadState(l.o.Dirs.State); err == nil && st.Address != "" {
		own[strings.ToLower(st.Address)] = true
	}
	return func(email string) bool { return own[strings.ToLower(email)] }
}

// keylessAddresses reports whether an address is the account's without its
// key being unlocked, so that pcb cannot send from it: an enabled one, which
// calendar-user-address-set advertises (Addresses), or the one it logged in
// with.
func (l *Local) keylessAddresses() func(string) bool {
	var login string
	if st, err := store.LoadState(l.o.Dirs.State); err == nil {
		login = st.Address
	}
	l.r.kmu.RLock()
	defer l.r.kmu.RUnlock()
	if l.r.ks == nil {
		return keylessAddresses(nil, nil, login)
	}
	return keylessAddresses(l.r.ks.u.Addresses, l.r.ks.own, login)
}

// keylessAddresses is Local.keylessAddresses for the addresses addrs, the
// unlocked keyrings own (by lower-case email) and the login address.
func keylessAddresses(addrs []gpa.Address, own map[string]*crypto.KeyRing, login string) func(string) bool {
	out := map[string]bool{}
	for _, email := range append(enabledAddresses(addrs), login) {
		email = strings.ToLower(email)
		if _, unlocked := own[email]; !unlocked && email != "" {
			out[email] = true
		}
	}
	return func(email string) bool { return out[strings.ToLower(email)] }
}

// accountAddresses is every address ownFor, for an event invited at alias
// ("": none), and keylessAddresses take for the account's.
func (l *Local) accountAddresses(alias string) []string {
	var login string
	if st, err := store.LoadState(l.o.Dirs.State); err == nil {
		login = st.Address
	}
	l.r.kmu.RLock()
	defer l.r.kmu.RUnlock()
	if l.r.ks == nil {
		return accountAddresses(nil, nil, login, alias)
	}
	return accountAddresses(l.r.ks.u.Addresses, l.r.ks.own, login, alias)
}

// accountAddresses is Local.accountAddresses for the addresses addrs, the
// unlocked keyrings own (by lower-case email) and the login address: in lower
// case, sorted, each once.
func accountAddresses(addrs []gpa.Address, own map[string]*crypto.KeyRing, login, alias string) []string {
	out := slices.AppendSeq(append(enabledAddresses(addrs), login, alias), maps.Keys(own))
	for i := range out {
		out[i] = strings.ToLower(out[i])
	}
	slices.Sort(out)
	return slices.DeleteFunc(slices.Compact(out), func(email string) bool { return email == "" })
}

// sourced is an occurrence with the component it comes from.
type sourced struct {
	AgendaOccurrence
	src EventData
}

// expandObject expands one rendered object over the query's range. last is
// set when the series' cap cut the expansion: the start of its last
// occurrence, which the page must not reach. An object that cannot be read
// is an error refusalOf names.
func expandObject(cal, calType string, obj Object, q agendaQuery, own func(string) bool) (out []sourced, last *int64, err error) {
	master, overrides, err := splitObject(obj.Data)
	if err != nil {
		return nil, nil, err
	}
	occ, truncated, err := ical.Expand(master, overrides, q.from, q.to, q.loc, MaxSeriesOccurrences)
	if err != nil {
		return nil, nil, err
	}
	data, err := ical.DecodeEvent(obj.Data)
	if err != nil {
		return nil, nil, err
	}
	if truncated && len(occ) > 0 {
		v := occ[len(occ)-1].Start.Unix()
		last = &v
	}
	form := data.Start
	if data.RecurrenceID != nil { // an occurrence without its series
		form = *data.RecurrenceID
	}
	for _, o := range occ {
		src := data
		var rid *EventTime
		if o.RecurrenceID != nil {
			if ov := overrideOf(data, *o.RecurrenceID, q.loc); o.Override && ov != nil {
				src, rid = *ov, ov.RecurrenceID
			} else {
				t := ridInForm(*o.RecurrenceID, form, q.loc)
				rid = &t
			}
		}
		organizer := src.Organizer
		if organizer == nil {
			organizer = data.Organizer
		}
		out = append(out, sourced{src: src, AgendaOccurrence: AgendaOccurrence{
			Ref:               EventRef{CalendarID: cal, UID: obj.UID, RecurrenceID: rid},
			ETag:              obj.ETag,
			Occurrence:        o,
			Summary:           src.Summary,
			Location:          src.Location,
			Description:       src.Description,
			CalendarType:      calType,
			ExternalOrganizer: organizer != nil && !own(organizer.Email),
			Invitation:        invitationOf(src, data, own),
			Busy:              src.Transp != "TRANSPARENT" && src.Status != "CANCELLED" && !declinedByAccount(src, data, own),
		}})
	}
	return out, last, nil
}

// declinedByAccount: the account itself declined src (its answer,
// accountAnswer, is declined), so the time is free for it. Another
// attendee's decline says nothing of the account.
func declinedByAccount(src, data EventData, own func(string) bool) bool {
	return accountAnswer(src, data, own) == AnswerDeclined
}

// splitObject is a rendered object's master (zero when it has none) and
// overrides.
func splitObject(data []byte) (master ical.Component, overrides []ical.Component, err error) {
	comps, err := ical.Parse(data)
	if err != nil {
		return master, nil, err
	}
	if len(comps) != 1 || !strings.EqualFold(comps[0].Name, "VCALENDAR") {
		return master, nil, errors.New("an event object is one VCALENDAR")
	}
	for _, ev := range comps[0].Subs("VEVENT") {
		if _, ok := ev.Get("RECURRENCE-ID"); ok {
			overrides = append(overrides, ev)
			continue
		}
		if master.Name != "" {
			return master, nil, errors.New("two VEVENTs without RECURRENCE-ID")
		}
		master = ev
	}
	return master, overrides, nil
}

// overrideOf is the component of data whose RECURRENCE-ID, read in loc,
// is the instant rid; nil if none.
func overrideOf(data EventData, rid time.Time, loc *time.Location) *EventData {
	if data.RecurrenceID != nil {
		return &data
	}
	for i := range data.Overrides {
		if t := data.Overrides[i].RecurrenceID; t != nil && sameInstant(*t, rid, loc) {
			return &data.Overrides[i]
		}
	}
	return nil
}

// sameInstant: t, read in loc, is the occurrence instant at.
func sameInstant(t EventTime, at time.Time, loc *time.Location) bool {
	w := at.In(loc)
	switch {
	case t.Date != "":
		return w.Format(time.DateOnly) == t.Date
	case t.Floating:
		return w.Format("20060102T150405") == t.At.Format("20060102T150405")
	}
	return t.At.Equal(at)
}

// ridInForm is the recurrence ID at (an occurrence's original start, read
// in loc) written in form's value type (rulings R10).
func ridInForm(at time.Time, form EventTime, loc *time.Location) EventTime {
	w := at.In(loc)
	switch {
	case form.Date != "":
		return EventTime{Date: w.Format(time.DateOnly)}
	case form.Floating:
		return EventTime{At: time.Date(w.Year(), w.Month(), w.Day(), w.Hour(), w.Minute(), w.Second(), 0, time.UTC), Floating: true}
	case form.TZID != "":
		return EventTime{At: at.In(form.At.Location()), TZID: form.TZID}
	}
	return EventTime{At: at.UTC()}
}

// refusalOf names why an object cannot be read or changed: the codec's
// refusal under the pcb prefix, else a stored object that does not parse.
func refusalOf(err error) *WriteRefusal {
	var wr *WriteRefusal
	if errors.As(err, &wr) {
		return wr
	}
	var r *ical.Refusal
	if errors.As(err, &r) {
		code := string(r.Code)
		if !strings.HasPrefix(code, "pcb:") {
			code = "pcb:" + code
		}
		return refused(code, r.Reason)
	}
	return refused("pcb:"+string(ical.BadData), "the stored event cannot be read")
}

// unreadable is a MustAct: the event cannot be read (ruling R9).
func unreadable(err error) error {
	r := refusalOf(err)
	return writeFail(exitcode.MustAct, fmt.Errorf("the event cannot be read (%s): %s", r.Code, r.Reason),
		"open it in the Proton web app")
}

// editRefused is a MustAct for a change pcb refuses: the codec's refusal
// or a stored object that does not parse, as a *WriteRefusal.
func editRefused(err error) error {
	return writeFail(exitcode.MustAct, refusalOf(err), "pcb does not make this change; make it in the Proton web app")
}

// writeError maps PutObject's and DeleteObject's errors: a *WriteRefusal
// becomes a MustAct (the agent cannot fix it by asking again), the rest is
// kept.
func writeError(err error) error {
	var ee *exitcode.Error
	var wr *WriteRefusal
	if errors.As(err, &ee) && errors.As(err, &wr) {
		return &exitcode.Error{Code: exitcode.MustAct, Err: ee.Err, Hint: ee.Hint}
	}
	return err
}

// Event implements Agenda.
func (l *Local) Event(ctx context.Context, ref EventRef) (EventDetail, error) {
	if err := checkRef(ref); err != nil {
		return EventDetail{}, err
	}
	obj, err := l.agendaObject(ctx, ref)
	if err != nil {
		return EventDetail{}, err
	}
	master, overrides, err := splitObject(obj.Data)
	if err == nil {
		// Expand reads every component's times and rule whatever the
		// range: it refuses what the agenda cannot list, with a code.
		_, _, err = ical.Expand(master, overrides, time.Unix(0, 0), time.Unix(1, 0), time.UTC, 1)
	}
	var data EventData
	if err == nil {
		data, err = ical.DecodeEvent(obj.Data)
	}
	if err != nil {
		return EventDetail{}, unreadable(err)
	}
	own := l.ownFor(ref.UID)
	d := EventDetail{Ref: ref, ETag: obj.ETag, ReadOnly: true, Data: data, Own: own,
		ExternalOrganizer: data.Organizer != nil && !own(data.Organizer.Email),
		Invitation:        invitationOf(data, data, own)}
	err = l.withCache(func(db *cache.Cache) error {
		c, err := l.syncedCalendar(ctx, db, ref.CalendarID)
		d.CalendarType = c.Type
		return l.fail(err)
	})
	if err != nil {
		return EventDetail{}, err
	}
	if ck := l.r.calKeys(ref.CalendarID); ck != nil {
		writable, _ := l.r.advertised(ref.CalendarID, ck)
		d.ReadOnly = !writable
	}
	return d, nil
}

// CreateEvent implements Agenda: a new UID, written with If-None-Match: *.
func (l *Local) CreateEvent(ctx context.Context, calID string, f EventFields) (EventRef, string, error) {
	if calID == "" {
		return EventRef{}, "", usage("a calendar is required", "pass the calendar's ID")
	}
	uid := newEventUID()
	body, err := ical.NewEvent(uid, f, l.o.Now())
	if err != nil {
		return EventRef{}, "", editRefused(err)
	}
	if _, err := l.PutObject(ctx, calID, ObjectName(uid), body, Precondition{IfNoneMatchAny: true}); err != nil {
		return EventRef{}, "", writeError(err)
	}
	ref := EventRef{CalendarID: calID, UID: uid}
	return ref, l.etagOf(ctx, ref), nil
}

// UpdateEvent implements Agenda.
func (l *Local) UpdateEvent(ctx context.Context, ref EventRef, etag string, scope EditScope, f EventFields, dryRun bool) (UpdateResult, error) {
	obj, err := l.editTarget(ctx, ref, etag, scope)
	if err != nil {
		return UpdateResult{}, err
	}
	body, err := ical.ApplyEdit(obj.Data, scope, ref.RecurrenceID, f, l.o.Now())
	if err != nil {
		return UpdateResult{}, editRefused(err)
	}
	if dryRun {
		before, err := ical.DecodeEvent(obj.Data)
		if err != nil {
			return UpdateResult{}, unreadable(err)
		}
		after, err := ical.DecodeEvent(body)
		if err != nil {
			return UpdateResult{}, unreadable(err)
		}
		return UpdateResult{ETag: etag, Before: before, After: after, Dropped: droppedOccurrences(obj.Data, body, scope, l.o.Now())}, nil
	}
	if _, err := l.PutObject(ctx, ref.CalendarID, obj.Name, body, Precondition{IfMatch: etag}); err != nil {
		return UpdateResult{}, writeError(err)
	}
	return UpdateResult{ETag: l.etagOf(ctx, ref)}, nil
}

// DeleteEvent implements Agenda: the whole object (series), or an EXDATE
// written with PutObject (occurrence).
func (l *Local) DeleteEvent(ctx context.Context, ref EventRef, etag string, scope EditScope, decline bool) (told bool, err error) {
	obj, err := l.editTarget(ctx, ref, etag, scope)
	if err != nil {
		return false, err
	}
	if scope == ScopeSeries {
		d := declineAsk
		if decline {
			d = declineAgreed
		}
		told, err := l.deleteObject(ctx, ref.CalendarID, obj.Name, Precondition{IfMatch: etag}, d)
		return told, writeError(err)
	}
	body, err := ical.DeleteOccurrence(obj.Data, *ref.RecurrenceID, l.o.Now())
	if err != nil {
		return false, editRefused(err)
	}
	if _, err := l.PutObject(ctx, ref.CalendarID, obj.Name, body, Precondition{IfMatch: etag}); err != nil {
		return false, writeError(err)
	}
	return false, nil
}

func checkRef(ref EventRef) error {
	if ref.CalendarID == "" || ref.UID == "" {
		return usage("an event needs its calendar and UID", "use an event's ID from a list")
	}
	return nil
}

// editTarget checks an edit's arguments and returns the object it changes,
// whose ETag must still be etag (as the cache knows it; the write checks
// Proton's).
func (l *Local) editTarget(ctx context.Context, ref EventRef, etag string, scope EditScope) (Object, error) {
	if err := checkRef(ref); err != nil {
		return Object{}, err
	}
	switch {
	case etag == "":
		return Object{}, usage("a change needs the ETag the event was read with", "read the event, then retry with its ETag")
	case scope != ScopeSeries && scope != ScopeOccurrence:
		return Object{}, usage(fmt.Sprintf("the scope must be %s or %s", ScopeSeries, ScopeOccurrence), "say which the change is for")
	case scope == ScopeOccurrence && ref.RecurrenceID == nil:
		return Object{}, usage("an occurrence change needs the occurrence's ID", "use the occurrence's ID from a list, or the series scope")
	}
	obj, err := l.agendaObject(ctx, ref)
	if err != nil {
		return Object{}, err
	}
	if obj.ETag != etag {
		return Object{}, preconditionFailed()
	}
	return obj, nil
}

// agendaObject is the rendered object ref names; ErrNoSuchObject when it
// has none.
func (l *Local) agendaObject(ctx context.Context, ref EventRef) (Object, error) {
	objs, err := l.ObjectsByUID(ctx, ref.CalendarID, []string{ref.UID})
	if err != nil {
		return Object{}, err
	}
	if len(objs) != 1 || objs[0].Missing {
		return Object{}, noSuchObject()
	}
	return objs[0], nil
}

// etagOf is the ETag of the object ref names after a write, "" if it
// cannot be read: the write is done either way.
func (l *Local) etagOf(ctx context.Context, ref EventRef) string {
	obj, err := l.agendaObject(ctx, ref)
	if err != nil {
		return ""
	}
	return obj.ETag
}

// newEventUID is a random UUID (version 4), as Thunderbird names events.
func newEventUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// InvitationAnswer is an answer to an invitation: AnswerAccepted,
// AnswerTentative or AnswerDeclined.
type InvitationAnswer = mail.Answer

// RespondPreview is an answer to an invitation as planned, before anything
// is sent: the address its email leaves from, the organizer it goes to, the
// event's title (a third party's text) and the ETag of the object it was
// planned on.
type RespondPreview struct {
	From, Organizer, Title, ETag string
}

// RespondResult is how an answer went. Reply is one of the Reply values;
// Note says why an answer is not recorded (ReplyNotRecorded).
type RespondResult struct {
	Reply  string `json:"reply"`
	Answer string `json:"answer"`
	Note   string `json:"note,omitempty"`
}

// The values of RespondResult.Reply.
const (
	// ReplySent: the email left and Proton holds the answer.
	ReplySent = "sent"
	// ReplyRecordedLater: the email left; the status or the alarms are
	// written in the background (design §6.4).
	ReplyRecordedLater = "recorded-later"
	// ReplyNotRecorded: the email left, then the event changed (the
	// organizer changed it, it is gone, it was answered elsewhere): pcb gave
	// the answer up and does not record it.
	ReplyNotRecorded = "not-recorded"
	// ReplyNone: the account's answer was already this one; nothing was
	// sent or written.
	ReplyNone = "none"
)

// PreviewRespond implements Agenda.
func (l *Local) PreviewRespond(ctx context.Context, ref EventRef, answer InvitationAnswer) (RespondPreview, error) {
	w, a, etag, err := l.respondPlan(ctx, ref, answer, "")
	if err != nil {
		return RespondPreview{}, err
	}
	w.unlock()
	return RespondPreview{From: a.From, Organizer: a.Organizer, Title: a.Title, ETag: etag}, nil
}

// RespondInvitation implements Agenda: the answer is planned from the
// cached rows (respondPlan), on the version the person was asked about
// (etag, under the calendar's lock; then AnswerWrite.Seen: one the
// organizer changed since at Proton is ErrPreconditionFailed), and runs as
// a CalDAV answer does (Local.answer). Its alarms follow Proton's rule
// (answerAlarms) when the status changes, as Local.answer reads it from
// Proton (AnswerWrite.AlarmsOnChange): when Proton already holds this
// answer, nothing is sent nor written, whatever the cache said.
func (l *Local) RespondInvitation(ctx context.Context, ref EventRef, answer InvitationAnswer, etag, comment string) (RespondResult, error) {
	switch on, err := l.answersSwitch(); {
	case err != nil:
		return RespondResult{}, err
	case !on:
		return RespondResult{}, answersOff()
	}
	pre, cancel := l.preSendContext(ctx)
	defer cancel()
	w, a, _, err := l.respondPlan(pre, ref, answer, etag)
	if err != nil {
		return RespondResult{}, l.unsent(ctx, pre, ref.CalendarID, err)
	}
	a.Seen, a.AlarmsOnChange = true, true
	// As a PUT's answer (executeAnswer): alarms saved while it waits for its
	// turn replace these.
	alarms := l.holdAlarms(ref.CalendarID, ref.UID, []PersonalWrite{answerAlarms(a)})
	defer l.releaseAlarms(alarms)
	w.unlock()
	out, err := l.answer(ctx, ref.CalendarID, ref.UID, a, alarms, comment)
	if err != nil {
		return RespondResult{}, err
	}
	res := RespondResult{Reply: ReplyRecordedLater, Answer: string(answer)}
	switch {
	case out.Reply == replyNone:
		res.Reply = ReplyNone
	case out.Recorded:
		res.Reply = ReplySent
	case out.Dropped != "":
		res.Reply, res.Note = ReplyNotRecorded, "the reply was sent, but pcb does not record the answer: "+out.Dropped
	}
	return res, nil
}

// respondPlan is the AnswerWrite of an agent's answer to the invitation ref
// names, built from the cached rows (answerFrom picks the address, one of the
// account's before the alias of the event's record, then answerWriteFor,
// routeAnswer), and the object's ETag; one other than want (when not empty) is
// ErrPreconditionFailed. On success the calendar's lock is held:
// the caller unlocks w. ref names the series: an occurrence is
// RefuseInvitationOccurrence, before anything is read.
func (l *Local) respondPlan(ctx context.Context, ref EventRef, answer InvitationAnswer, want string) (*write, AnswerWrite, string, error) {
	if err := checkRef(ref); err != nil {
		return nil, AnswerWrite{}, "", err
	}
	switch {
	case ref.RecurrenceID != nil:
		return nil, AnswerWrite{}, "", answerRefused(refused(RefuseInvitationOccurrence, reasonOccurrence))
	case answer.PartStat() == "":
		return nil, AnswerWrite{}, "", usage("an invitation is answered accepted, tentative or declined", "give one of the three")
	case l.closed.Load():
		return nil, AnswerWrite{}, "", errClosed()
	}
	if err := l.waitingErr(); err != nil {
		return nil, AnswerWrite{}, "", err
	}
	w, err := l.beginWrite(ctx, ref.CalendarID)
	if err != nil {
		return nil, AnswerWrite{}, "", err
	}
	st, err := l.read(ctx, w, ref.UID, "")
	if err == nil && !st.live {
		err = noSuchObject()
	}
	var etag string
	if err == nil {
		answers, invites := l.switches(ctx)
		etag, err = l.etagNow(w, st.group, answers, invites)
	}
	if err == nil && want != "" && etag != want {
		err = preconditionFailed() // the person was asked about another version
	}
	if err != nil {
		w.unlock()
		return nil, AnswerWrite{}, "", err
	}
	account, keyless := l.ownAddresses(), l.keylessAddresses() // before withKeys: they take the keys' lock themselves
	own := l.ownWith(account, ref.UID)
	var a AnswerWrite
	err = l.withKeys(w, func(_ *calendar.Access, k GroupKeys) error {
		g := OpenGroup(st.group, k)
		from, err := answerFrom(g, account, keyless)
		if _, ok := errors.AsType[*WriteRefusal](err); ok { // from none of the account's: from the alias, if it is invited
			from, err = answerFrom(g, own, keyless)
		}
		if err == nil {
			a, err = answerWriteFor(g, answer, from, own)
		}
		var r *WriteRefusal
		if errors.As(err, &r) {
			return answerRefused(r)
		}
		if err != nil {
			return w.planError(err)
		}
		return nil
	})
	if err == nil {
		err = l.routeAnswer(ref.UID, &a)
		if r, ok := errors.AsType[*WriteRefusal](err); ok {
			err = answerRefused(r)
		}
	}
	if err != nil {
		w.unlock()
		return nil, AnswerWrite{}, "", err
	}
	return w, a, etag, nil
}

// AnswerRefusedHint is the hint of an agent's answer pcb refuses: nothing
// left. Not refusal's "make it in the Proton web app": the web app does not
// answer the account's own event, one occurrence or a cancelled invitation
// either (live, E21 16.2.4).
const AnswerRefusedHint = "nothing was sent"

// answerRefused is r, an agent's answer pcb refuses, as a Usage error.
func answerRefused(r *WriteRefusal) error {
	return writeFail(exitcode.Usage, r, AnswerRefusedHint)
}

// answerAlarms is Proton's rule for the alarms of an answered invitation's
// master row (design §6.5): the calendar's defaults on accepted or
// tentative, none on declined. The row's colour is read from it when the
// alarms are written (recoloured).
func answerAlarms(a AnswerWrite) PersonalWrite {
	return PersonalWrite{EventID: a.MasterID, Defaults: a.Answer != mail.AnswerDeclined}
}

// answersOff refuses an agent's answer while the account's answers switch
// is off.
func answersOff() error {
	return usage("answering invitations is off for this account", "pcb account answers on")
}
