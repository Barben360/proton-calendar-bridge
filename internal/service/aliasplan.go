package service

// The planner of the invitations forwarded from an alias (design
// 2026-12-16-alias-invitations §4.3, §5.2): given one email, the event's
// rows and pcb's record of it, it decides the operations that bring the
// calendar to what the organizer sent, and the record as it will be once
// they are confirmed. Proton applies none of these changes itself. Like the
// rest of the planner (writeplan.go), it does no I/O and reads no clock.

import (
	"crypto/sha1" //nolint:gosec // G505: Proton defines X-PM-TOKEN as a SHA-1; it protects nothing here
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/cards"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/winzone"
)

// Why an email changes nothing, as the activity list shows it. Fixed texts:
// no title, address or UID.
const (
	reasonAliasUnreadable = "the email holds no invitation pcb can read"
	reasonAliasNotGuest   = "the alias is not among the guests"
	reasonAliasDirect     = "your Proton address is invited too: Proton adds it itself"
	reasonAliasSender     = "sent by someone else than the organizer"
	reasonAliasMismatch   = "it does not match the event in your calendar"
	reasonAliasThere      = "the event was already in your calendar"
	reasonAliasRecurrence = "Proton Calendar cannot store how it repeats"
	reasonAliasOver       = "the event is over"
	reasonAliasMovedDate  = "you moved this date to another calendar"
	reasonAliasRefused    = "Proton Calendar refused the change" // or never took it (aliasGiveUp)
)

// aliasRestoreWindow is how long after a series' email pcb puts back the
// dates Proton deletes on receiving it.
const aliasRestoreWindow = 10 * time.Minute

// aliasIgnored is an email that changes nothing, and never will.
type aliasIgnored struct{ Reason string }

func (e aliasIgnored) Error() string { return "the email is ignored: " + e.Reason }

// aliasMail is a forwarded email read as an invitation: a REQUEST, or a
// CANCEL (Cancel). Organizer is the bare address of the ORGANIZER, the same
// on every VEVENT. In never holds Proton's transport lines nor a COMMENT
// (readAliasMail).
type aliasMail struct {
	mail.Forwarded
	Cancel         bool
	UID, Organizer string
	In             ical.Incoming
}

// readAliasMail reads f's calendar file. An email that is no invitation to
// the alias, or is one Proton handles itself (an address of own's is a
// guest or the organizer), is an aliasIgnored. A CANCEL need not name the
// alias: Google sends some without any ATTENDEE.
//
// Left out of the file: X-PM-SESSION-KEY and the guests' X-PM-TOKEN
// (ical.ParseLenient), X-PM-SHARED-EVENT-ID, all of the organizer's own
// event; and COMMENT, which in a stored event is the person's note. A
// Windows time zone name (Outlook) becomes its IANA name.
func readAliasMail(f mail.Forwarded, own func(string) bool) (aliasMail, error) {
	unreadable := aliasIgnored{reasonAliasUnreadable}
	top, err := ical.Parse(f.ICS)
	if err != nil || len(top) != 1 {
		return aliasMail{}, unreadable
	}
	m := aliasMail{Forwarded: f}
	method, _ := top[0].Get("METHOD")
	switch strings.ToUpper(strings.TrimSpace(method.Value)) {
	case "REQUEST":
	case "CANCEL":
		m.Cancel = true
	default:
		return aliasMail{}, unreadable
	}
	for _, it := range top[0].Items {
		if it.Comp != nil && strings.EqualFold(it.Comp.Name, "VEVENT") {
			cleanAliasEvent(it.Comp)
		}
	}
	if m.In, err = ical.ParseLenient(top[0].Bytes()); err != nil {
		return aliasMail{}, unreadable
	}
	m.UID = m.In.UID
	invited := false
	for _, we := range m.all() {
		p, _ := we.Comp.Get("ORGANIZER")
		organizer := calAddress(p.Value)
		if organizer == "" || m.Organizer != "" && !strings.EqualFold(organizer, m.Organizer) {
			return aliasMail{}, unreadable
		}
		m.Organizer = organizer
		if own(organizer) {
			return aliasMail{}, aliasIgnored{reasonAliasDirect}
		}
		for _, p := range we.Comp.Props() {
			if !strings.EqualFold(p.Name, "ATTENDEE") {
				continue
			}
			email := calAddress(p.Value)
			if own(email) {
				return aliasMail{}, aliasIgnored{reasonAliasDirect}
			}
			invited = invited || strings.EqualFold(email, f.Alias)
		}
	}
	if !invited && !m.Cancel {
		return aliasMail{}, aliasIgnored{reasonAliasNotGuest}
	}
	return m, nil
}

// cleanAliasEvent removes from c the lines pcb never takes from a file and
// gives its times IANA zones (readAliasMail).
func cleanAliasEvent(c *ical.Component) {
	c.Items = slices.DeleteFunc(c.Items, func(it ical.Item) bool {
		return it.Comp == nil && (strings.EqualFold(it.Prop.Name, "X-PM-SHARED-EVENT-ID") || strings.EqualFold(it.Prop.Name, "COMMENT"))
	})
	for i, it := range c.Items {
		if it.Comp != nil {
			continue
		}
		tzid, ok := it.Prop.Param("TZID")
		if !ok {
			continue
		}
		if _, err := time.LoadLocation(tzid); err == nil {
			continue // "UTC" is both a Windows name and an IANA one
		}
		if name, ok := winzone.IANA(tzid); ok {
			c.Items[i].Prop = it.Prop.WithParam("TZID", name)
		}
	}
}

// all are the file's VEVENTs: the series or single event, then the dates.
func (m aliasMail) all() []ical.WriteEvent {
	var out []ical.WriteEvent
	if m.In.Master != nil {
		out = append(out, *m.In.Master)
	}
	for _, rid := range sortedKeys(m.In.Exceptions) {
		out = append(out, m.In.Exceptions[rid])
	}
	return out
}

// about reports whether m names the organizer and the alias of ev.
func (m aliasMail) about(ev store.AliasEvent) bool {
	return strings.EqualFold(m.Organizer, ev.Organizer) && strings.EqualFold(m.Alias, ev.Alias)
}

// copyFor reports whether m is the email of ev's organizer to another alias
// of the person, invited beside ev's own, which gets the same in its email.
func (m aliasMail) copyFor(ev store.AliasEvent) bool {
	return !strings.EqualFold(m.Alias, ev.Alias) && strings.EqualFold(m.Organizer, ev.Organizer) &&
		slices.ContainsFunc(m.all(), func(we ical.WriteEvent) bool { _, ok := attendeeLine(we.Comp, ev.Alias); return ok })
}

// mayChange reports whether m comes from a known sender: the one whose
// email added ev, until the organizer's own address wrote (takeOver), or that
// address. ORGANIZER alone proves nothing: every guest holds the file.
func (m aliasMail) mayChange(ev store.AliasEvent) bool {
	return m.Sender != "" && (strings.EqualFold(m.Sender, ev.Sender) || strings.EqualFold(m.Sender, ev.Organizer))
}

// takeOver makes the sender of m the one ev trusts, and its answers go to m's
// reverse alias, from the address it arrived at, if m is about ev and comes
// from the organizer's own address. The sender whose email added ev, which may
// be any other guest, is then nobody: its reverse alias goes even when m has
// none, and ev cannot be answered until the organizer gives one. One they gave
// before stays. Whether m is newer, or changes anything, does not matter.
func (m aliasMail) takeOver(ev *store.AliasEvent) {
	if !m.about(*ev) || !strings.EqualFold(m.Sender, ev.Organizer) {
		return
	}
	if m.ReverseAlias != "" || !strings.EqualFold(ev.Sender, ev.Organizer) {
		ev.ReverseAlias, ev.MailboxID = m.ReverseAlias, m.AddressID
	}
	ev.Sender = m.Sender
}

// attendeeToken is Proton's X-PM-TOKEN of a guest: it ties the ATTENDEE
// line, encrypted, to the guest's status on the row.
func attendeeToken(uid, email string) string {
	sum := sha1.Sum([]byte(uid + strings.ToLower(email))) //nolint:gosec // G401: as Proton computes it
	return hex.EncodeToString(sum[:])
}

// aliasPlan is what an email does. Write may hold no operation. Event is
// the record once Write is confirmed, to be saved even without operations
// (an adopted event, a deletion found out); its UID is empty when pcb keeps
// no record of the event. Before, set when there are operations, is the
// record to save before Write is sent and to keep until it is confirmed:
// the one known, or for a new event the planned one, all Pending.
// Their CalendarID is the record's: the caller sets it on a new one. Kind
// and Reason are the activity to show, Kind empty for none. Skipped are the
// dates the email would change were they not in DeletedDates.
type aliasPlan struct {
	Write   WritePlan
	Before  store.AliasEvent
	Event   store.AliasEvent
	Kind    store.ActivityKind
	Reason  string
	Skipped []int64
}

// aliasPlanner plans one email over an event.
type aliasPlanner struct {
	planner
	ev     store.AliasEvent // the record, changed as the plan goes
	master *row             // the series' row, or the single event's; nil: none
	known  ical.Component   // the times of the series the record last confirmed (seriesTimes); zero: none
	dates  map[int64]*row   // the changed dates' rows
	series ical.Component   // the master as it will be; zero: none
	floor  int              // the lowest SEQUENCE Proton takes for a date
	answer *int             // the alias's status on the series, when this plan sets it
	head   *events.Op       // the master's operation
	ops    map[int64]events.Op
	drops  []events.Op
}

// planAliasMail plans m over current, the rows of its UID, and rec, pcb's
// record of the event (nil: none).
//
// Applied is what is newer than the record: a higher SEQUENCE, or the same
// with a later DTSTAMP, the series and each date compared with themselves
// alone (newer). An email whose write failed, or was not confirmed, must be
// planned again before the event's next ones: it is judged against the
// record, not the rows, which may hold it already (moves). Emails may also
// arrive out of order by themselves: a date's is not applied when it was
// written before the series last moved or was cancelled whole (stale), and
// the series' spares the dates written after it. Only the event's organizer, or
// the sender rec trusts, changes it (mayChange). A version still Pending whose
// row exists is a write pcb did not see confirmed: the email is planned as
// an update over it, nothing compared. With adopt, rows without a record
// that name the same organizer and alias get one, from the organizer's own
// address alone.
//
// Not newer, a deleted event, the cancellation of an unknown one and the copy
// sent to another alias of the person (copyFor) plan nothing, Kind empty. An
// event whose own row is gone (for single dates, the date's) was deleted by
// the person: the record says so from then on. The caller first looks for it
// in the other calendars.
//
// Errors are faults and, as *WriteRefusal, rows pcb cannot read or may not
// write again.
func planAliasMail(current Group, rec *store.AliasEvent, m aliasMail, adopt bool, d Defaults) (aliasPlan, error) {
	if err := checkAliasInputs(current, m.UID, d); err != nil {
		return aliasPlan{}, err
	}
	var out aliasPlan
	if rec != nil {
		out.Event = cloneAliasEvent(*rec)
	}
	ignored := func(reason string) (aliasPlan, error) {
		return aliasPlan{Event: out.Event, Kind: store.ActivityAliasIgnored, Reason: reason}, nil
	}
	known := len(current.Rows) > 0
	switch {
	case rec == nil && !known && m.Cancel, rec != nil && (rec.Deleted || m.copyFor(*rec)):
		return out, nil
	case rec == nil && known && !adopt:
		return ignored(reasonAliasThere)
	case rec != nil && !m.about(*rec):
		return ignored(reasonAliasMismatch)
	case rec != nil && !m.mayChange(*rec):
		return ignored(reasonAliasSender)
	}
	pl, err := newAliasPlanner(current, out.Event, d)
	if err != nil {
		return aliasPlan{}, err
	}
	if rec == nil {
		pl.ev = store.AliasEvent{
			UID: m.UID, Alias: m.Alias, ReverseAlias: m.ReverseAlias, MailboxID: m.AddressID, Organizer: m.Organizer, Sender: m.Sender,
		}
		if known && !pl.adopt() {
			return ignored(reasonAliasThere)
		}
		if known && !strings.EqualFold(m.Sender, pl.ev.Organizer) {
			return ignored(reasonAliasSender)
		}
	}
	deleted := pl.deleted()
	whole := !deleted && m.In.Master != nil && newerAlias(pl.ev.Series, *m.In.Master, pl.master)
	added := !known || pl.ev.Adding()
	var rids, skipped []int64
	for _, rid := range sortedKeys(m.In.Exceptions) {
		we, v := m.In.Exceptions[rid], pl.ev.Dates[rid]
		var have *store.AliasVersion
		if _, ok := pl.ev.Dates[rid]; ok {
			have = &v
		}
		// The dates of the series' own file are part of what it changes.
		if !whole && pl.stale(rid, stampOf(we.Comp)) || !newerAlias(have, we, pl.dates[rid]) {
			continue
		}
		if slices.Contains(pl.ev.DeletedDates, rid) {
			skipped = append(skipped, rid)
			continue
		}
		rids = append(rids, rid)
	}
	if rec != nil || known { // kept whatever the email does
		out.Event = cloneAliasEvent(pl.ev)
	}
	out.Skipped = skipped
	if deleted {
		return out, nil
	}
	if !whole && len(rids) == 0 {
		return out, nil
	}

	kind := store.ActivityAliasUpdated
	switch {
	case m.Cancel:
		kind = store.ActivityAliasCancelled
		err = pl.cancel(m, whole, rids)
	case m.In.Unwritable != nil || whole && pl.offRule(m.In.Master.Comp):
		return ignored(reasonAliasRecurrence)
	case (!known || whole && pl.master == nil) && m.over(d.Now):
		return ignored(reasonAliasOver)
	default:
		if added {
			kind = store.ActivityAliasAdded
		}
		err = pl.request(m, whole, rids)
	}
	if err != nil {
		return aliasPlan{}, err
	}
	if m.ReverseAlias != "" {
		pl.ev.ReverseAlias, pl.ev.MailboxID = m.ReverseAlias, m.AddressID
	}
	before := out.Event
	out = pl.plan()
	out.Skipped = skipped
	if len(out.Write.Ops) == 0 {
		return out, nil
	}
	out.Write.Created, out.Kind = !known, kind
	out.Before = beforeWrite(before, out.Event)
	return out, nil
}

// beforeWrite is the record to save before a write that leads to planned:
// have, the one known, or when there is none (no UID) planned with every
// version Pending.
func beforeWrite(have, planned store.AliasEvent) store.AliasEvent {
	if have.UID != "" {
		return have
	}
	planned = cloneAliasEvent(planned)
	if planned.Series != nil {
		planned.Series.Pending = true
	}
	for rid, v := range planned.Dates {
		v.Pending = true
		planned.Dates[rid] = v
	}
	return planned
}

// planAliasRestore plans putting back the dates of rec no row holds, which
// Proton deletes when the organizer renumbers the series: those of
// rec.Dates with an ICS or cancelled, unless in DeletedDates or in the
// series' EXDATE. Nothing without the series' row (the person deleted the event). Kind is
// empty: the organizer changed nothing.
func planAliasRestore(current Group, rec store.AliasEvent, d Defaults) (aliasPlan, error) {
	if err := checkAliasInputs(current, rec.UID, d); err != nil {
		return aliasPlan{}, err
	}
	pl, err := newAliasPlanner(current, cloneAliasEvent(rec), d)
	if err != nil {
		return aliasPlan{}, err
	}
	if rec.Deleted || pl.master == nil {
		return aliasPlan{Event: pl.ev}, nil
	}
	if err := pl.restore(); err != nil {
		return aliasPlan{}, err
	}
	out := pl.plan()
	if len(out.Write.Ops) > 0 {
		out.Before = beforeWrite(cloneAliasEvent(rec), out.Event)
	}
	return out, nil
}

func checkAliasInputs(current Group, uid string, d Defaults) error {
	switch {
	case uid == "" || uid != current.UID:
		return errors.New("planning an alias invitation: the event's UID is not the email's")
	case d.Now.IsZero():
		return errors.New("planning an alias invitation: no write time")
	case d.Own == nil:
		return errors.New("planning an alias invitation: the account's addresses are unknown")
	}
	return nil
}

func cloneAliasEvent(e store.AliasEvent) store.AliasEvent {
	if e.Series != nil {
		v := *e.Series
		e.Series = &v
	}
	e.Dates, e.DeletedDates = maps.Clone(e.Dates), slices.Clone(e.DeletedDates)
	return e
}

func newAliasPlanner(current Group, ev store.AliasEvent, d Defaults) (*aliasPlanner, error) {
	rows, _, err := checkGroup(current, d.Own)
	if err != nil {
		return nil, err
	}
	pl := &aliasPlanner{planner: planner{d: d}, ev: ev, ops: map[int64]events.Op{}}
	if pl.master, pl.dates = splitRows(rows); pl.master != nil {
		pl.series = pl.master.stored
		pl.floor, _ = sequence(pl.series)
	}
	if v := ev.Series; v != nil && !v.Pending {
		if in, ok := parseRecorded(v.ICS); ok && in.Master != nil {
			pl.known = in.Master.Comp
		}
	}
	return pl, nil
}

// plan is the operations planned, in the order Proton needs (the series,
// its dates by RECURRENCE-ID, the deletes), and the record.
func (pl *aliasPlanner) plan() aliasPlan {
	var ops []events.Op
	if pl.head != nil {
		ops = append(ops, *pl.head)
	}
	for _, rid := range sortedKeys(pl.ops) {
		ops = append(ops, pl.ops[rid])
	}
	pl.setEnds()
	return aliasPlan{Write: WritePlan{Ops: append(ops, pl.drops...), Notes: pl.notes}, Event: pl.ev}
}

// setEnds records when the last occurrence ends, as planned.
func (pl *aliasPlanner) setEnds() {
	var dates []ical.Component
	for rid, v := range pl.ev.Dates {
		if we, ok := recordedDate(v, rid); ok {
			dates = append(dates, we.Comp)
		}
	}
	if pl.series.Name != "" || len(dates) > 0 {
		pl.ev.Ends = lastEnd(pl.series, dates, time.UTC)
	}
}

// adopt fills the record of rows pcb has no record of from what they hold.
// It refuses (false) unless every row names the record's organizer and
// alias and may be written again. When the series last moved is not known:
// at the latest when its row was written, and before any date still there.
func (pl *aliasPlanner) adopt() bool {
	version := func(r *row) (store.AliasVersion, bool) {
		organizer, _ := r.stored.Get("ORGANIZER")
		_, guest := attendeeLine(r.stored, pl.ev.Alias)
		if !guest || !strings.EqualFold(calAddress(organizer.Value), pl.ev.Organizer) || r.resignable() != nil {
			return store.AliasVersion{}, false
		}
		return versionOfRow(r), true
	}
	if pl.master != nil {
		v, ok := version(pl.master)
		if !ok {
			return false
		}
		v.ICS, pl.known = seriesTimes(pl.master.stored), pl.master.stored
		pl.ev.Series, pl.ev.Digest, pl.ev.ChangedAt = &v, ical.SharedSignedDigest(pl.master.stored), v.Stamp
	}
	for rid, r := range pl.dates {
		v, ok := version(r)
		if !ok {
			return false
		}
		list, _, err := r.rowFields()
		if err != nil {
			return false
		}
		pl.record(rid, v, r.stored, list)
		if v.Stamp.Before(pl.ev.ChangedAt) {
			pl.ev.ChangedAt = v.Stamp
		}
	}
	pl.setEnds()
	return true
}

// deleted reports whether the person deleted the event, and records it: the
// series was there and its row is gone. While no series was, a date whose
// row is gone was deleted alone (DeletedDates): beside its series, Proton
// may have done it. What is Pending was maybe never there: it says nothing.
func (pl *aliasPlanner) deleted() bool {
	switch {
	case pl.master != nil:
	case pl.ev.Series != nil && !pl.ev.Series.Pending:
		pl.ev.Deleted = true
	default:
		for _, rid := range sortedKeys(pl.ev.Dates) {
			v := pl.ev.Dates[rid]
			if pl.dates[rid] == nil && len(v.ICS) > 0 && !v.Pending && !slices.Contains(pl.ev.DeletedDates, rid) {
				v.ICS = nil
				pl.ev.Dates[rid] = v
				pl.ev.DeletedDates = append(pl.ev.DeletedDates, rid)
			}
		}
	}
	return pl.ev.Deleted
}

// newerAlias reports whether we is to be applied over have, the version the
// record holds of the same occurrence (nil: none), whose row is r (nil:
// none). Over a Pending one, anything is when it has its row; without, the
// same email tried again is, one older than what came since is not.
func newerAlias(have *store.AliasVersion, we ical.WriteEvent, r *row) bool {
	if have == nil || have.Pending && r != nil {
		return true
	}
	seq, _ := sequence(we.Comp)
	stamp := stampOf(we.Comp)
	switch {
	case seq != have.Sequence:
		return seq > have.Sequence
	case have.Pending:
		return !stamp.Before(have.Stamp)
	}
	return stamp.After(have.Stamp)
}

// stale reports whether an email of the date rid, written at stamp, is
// older than a change of the series that settled that date: a move or a
// whole cancellation, or an email whose EXDATE names it. The DTSTAMPs are
// the only order between a date's emails and its series': of an organizer
// whose DTSTAMP does not grow from one email to the next, a late email may
// be applied, or a new one ignored. That limit is accepted.
func (pl *aliasPlanner) stale(rid int64, stamp time.Time) bool {
	if stamp.Before(pl.ev.ChangedAt) {
		return true
	}
	return pl.ev.Series != nil && stamp.Before(pl.ev.Series.Stamp) && ical.Excludes(pl.reference(), rid)
}

// reference is the series an email is compared with: as the record last
// confirmed it, and as its row holds it only when the record confirms none.
// The zero Component when there is neither.
func (pl *aliasPlanner) reference() ical.Component {
	if pl.known.Name == "" && pl.master != nil {
		return pl.master.stored
	}
	return pl.known
}

// moves reports whether c, the series sent, moves it: from where the record
// last confirmed it, not from its row, which may hold c already by a write
// pcb did not see confirmed (reference).
func (pl *aliasPlanner) moves(c ical.Component) bool {
	ref := pl.reference()
	return ref.Name != "" && moved(ref, c)
}

// seriesTimes is what the record keeps of the series c to tell its next
// move: its times, rule and EXDATEs, and nothing of its content or guests.
func seriesTimes(c ical.Component) []byte {
	out := ical.Component{Name: c.Name}
	for _, p := range c.Props() {
		switch strings.ToUpper(p.Name) {
		case "UID", "DTSTAMP", "DTSTART", "DTEND", "DURATION", "RRULE", "EXDATE":
			out.Items = append(out.Items, ical.Item{Prop: p})
		}
	}
	return out.Bytes()
}

// moved reports whether b happens at other times than a: another DTSTART,
// end or RRULE. EXDATE does not count.
func moved(a, b ical.Component) bool {
	times := func(c ical.Component) ical.Component {
		c = c.Clone()
		c.Items = slices.DeleteFunc(c.Items, func(it ical.Item) bool {
			return it.Comp == nil && (strings.EqualFold(it.Prop.Name, "EXDATE") || strings.EqualFold(it.Prop.Name, "RECURRENCE-ID"))
		})
		return c
	}
	return ical.IsSharedSignedChange(times(a), times(b))
}

// stampOf is c's DTSTAMP, zero when it has none that reads.
func stampOf(c ical.Component) time.Time {
	p, _ := c.Get("DTSTAMP")
	t, err := time.Parse("20060102T150405Z", strings.TrimSpace(p.Value))
	if err != nil {
		return time.Time{}
	}
	return t
}

// offRule reports whether c, the series sent, starts off its own rule,
// which Proton stores as other dates (planner.Plan refuses it too), unless
// the stored one already did.
func (pl *aliasPlanner) offRule(c ical.Component) bool {
	return ical.StartOffRule(c) != nil && (pl.master == nil || !ical.SameRecurrence(pl.master.stored, c))
}

// over reports whether every occurrence the file names ended by now.
func (m aliasMail) over(now time.Time) bool {
	var master ical.Component
	if m.In.Master != nil {
		master = m.In.Master.Comp
	}
	var dates []ical.Component
	for _, we := range m.In.Exceptions {
		dates = append(dates, we.Comp)
	}
	end := lastEnd(master, dates, time.UTC)
	return !end.IsZero() && !end.After(now)
}

// request applies a REQUEST: the series when whole, and the dates rids.
func (pl *aliasPlanner) request(m aliasMail, whole bool, rids []int64) error {
	if whole {
		c, err := pl.prepared(*m.In.Master)
		if err != nil {
			return err
		}
		v := versionOf(c, false)
		moves := pl.moves(c)
		status, err := pl.aliasStatus(pl.master, c, v.Stamp, moves)
		if err != nil {
			return err
		}
		op, c, _, err := pl.put(pl.master, c, status)
		if err != nil {
			return err
		}
		pl.answer, v.ICS = &status, seriesTimes(c)
		pl.head, pl.series, pl.ev.Series, pl.ev.Digest = &op, c, &v, ical.SharedSignedDigest(c)
		pl.floor, _ = sequence(c)
		if moves {
			pl.ev.ChangedAt = v.Stamp
		}
		pl.dropDates(m.In.Exceptions, v.Stamp, moves)
		if err := pl.keepDates(rids); err != nil {
			return err
		}
	}
	for _, rid := range rids {
		c, err := pl.prepared(m.In.Exceptions[rid])
		if err != nil {
			return err
		}
		if err := pl.putDate(rid, c, versionOf(c, false)); err != nil {
			return err
		}
	}
	if whole {
		pl.ev.RestoreUntil = time.Time{}
		if slices.ContainsFunc(slices.Collect(maps.Values(pl.ev.Dates)), func(v store.AliasVersion) bool { return len(v.ICS) > 0 }) {
			pl.ev.RestoreUntil = m.Time.Add(aliasRestoreWindow)
		}
	}
	return nil
}

func versionOf(c ical.Component, cancelled bool) store.AliasVersion {
	seq, _ := sequence(c)
	return store.AliasVersion{Sequence: seq, Stamp: stampOf(c), Cancelled: cancelled}
}

// versionOfRow is the version of a row the record does not know.
func versionOfRow(r *row) store.AliasVersion {
	status, _ := r.stored.Get("STATUS")
	return versionOf(r.stored, strings.EqualFold(status.Value, "CANCELLED"))
}

// dropDates deletes the changed dates that the series' email, written at
// stamp, leaves out: all of them when it moves the series, else those an
// EXDATE newly names. The dates the email names stay, and those written
// after it, which comes late. Nothing is kept of a dropped one: an older
// email is stale, and its next change is numbered from the series'.
func (pl *aliasPlanner) dropDates(named map[int64]ical.WriteEvent, stamp time.Time, moves bool) {
	gone := func(rid int64, written time.Time) bool {
		_, ok := named[rid]
		return !ok && !written.After(stamp) && (moves || ical.Excludes(pl.series, rid) && !ical.Excludes(pl.known, rid))
	}
	for _, rid := range sortedKeys(pl.dates) {
		v, ok := pl.ev.Dates[rid]
		if !ok { // a row the record does not know
			v.Stamp = stampOf(pl.dates[rid].stored)
		}
		if gone(rid, v.Stamp) {
			pl.drops = append(pl.drops, events.Op{Delete: &events.Delete{ID: pl.dates[rid].ID}})
			delete(pl.dates, rid)
		}
	}
	maps.DeleteFunc(pl.ev.Dates, func(rid int64, v store.AliasVersion) bool { return gone(rid, v.Stamp) })
}

// keepDates keeps the changed dates dropDates left, but rids, which the
// email replaces: those with a row raised to the series' SEQUENCE, below
// which Proton refuses them, those Proton already deleted put back, and
// those cancelled before the series was there made from it.
func (pl *aliasPlanner) keepDates(rids []int64) error {
	for _, rid := range sortedKeys(pl.dates) {
		if slices.Contains(rids, rid) {
			continue
		}
		v, ok := pl.ev.Dates[rid]
		if !ok {
			v = versionOfRow(pl.dates[rid])
		}
		if err := pl.restate(rid, v, pl.floor); err != nil {
			return err
		}
	}
	return pl.restore(rids...)
}

// restore puts back the recorded dates no row holds, but those of except.
// One cancelled before the series was there is made from it.
func (pl *aliasPlanner) restore(except ...int64) error {
	for _, rid := range sortedKeys(pl.ev.Dates) {
		v := pl.ev.Dates[rid]
		if pl.dates[rid] != nil || slices.Contains(except, rid) || slices.Contains(pl.ev.DeletedDates, rid) || ical.Excludes(pl.series, rid) {
			continue
		}
		var err error
		if v.Cancelled {
			err = pl.cancelMissing(rid, v)
		} else if we, ok := recordedDate(v, rid); ok {
			err = pl.putDate(rid, we.Comp, v)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// recordedDate is the date v keeps to write again; false when it keeps
// none.
func recordedDate(v store.AliasVersion, rid int64) (ical.WriteEvent, bool) {
	if len(v.ICS) == 0 {
		return ical.WriteEvent{}, false
	}
	in, ok := parseRecorded(v.ICS)
	if !ok {
		return ical.WriteEvent{}, false
	}
	we, ok := in.Exceptions[rid]
	return we, ok
}

// parseRecorded reads a VEVENT the record keeps (recordedBytes).
func parseRecorded(vevent []byte) (ical.Incoming, bool) {
	in, err := ical.ParseLenient(slices.Concat([]byte("BEGIN:VCALENDAR\r\n"), vevent, []byte("END:VCALENDAR\r\n")))
	return in, err == nil
}

// recordedBytes is c as the record keeps it: the statuses of list as
// PARTSTATs, and no token.
func recordedBytes(c ical.Component, list events.AttendeeList) []byte {
	c = c.Clone()
	applyStatuses(&c, list)
	return c.Bytes()
}

// applyStatuses sets c's PARTSTATs from list and removes the tokens.
func applyStatuses(c *ical.Component, list events.AttendeeList) {
	statuses := map[string]int{}
	for _, a := range list {
		statuses[a.Token] = a.Status
	}
	ical.ApplyRow(c, "", statuses)
}

// record keeps v for the date rid, whose row holds c with the statuses of
// list.
func (pl *aliasPlanner) record(rid int64, v store.AliasVersion, c ical.Component, list events.AttendeeList) {
	v.Pending, v.ICS = false, recordedBytes(c, list)
	if pl.ev.Dates == nil {
		pl.ev.Dates = map[int64]store.AliasVersion{}
	}
	pl.ev.Dates[rid] = v
}

// putDate plans the date rid with the content c, v being its version.
func (pl *aliasPlanner) putDate(rid int64, c ical.Component, v store.AliasVersion) error {
	seq, _ := sequence(c)
	setSequence(&c, max(seq, pl.floor))
	status, err := pl.dateStatus(rid, c, v.Stamp)
	if err != nil {
		return err
	}
	op, c, list, err := pl.put(pl.dates[rid], c, status)
	if err != nil {
		return err
	}
	pl.ops[rid] = op
	pl.record(rid, v, c, list)
	return nil
}

// put plans the organizer's content c over row r (nil: a new row), status
// being the alias's. The person's own data stays: the row's colour and
// notifications, and its notes (COMMENT). It returns what is written: the
// content and the guests' statuses.
func (pl *aliasPlanner) put(r *row, c ical.Component, status int) (events.Op, ical.Component, events.AttendeeList, error) {
	fail := func(err error) (events.Op, ical.Component, events.AttendeeList, error) {
		return events.Op{}, ical.Component{}, nil, err
	}
	seq, _ := sequence(c)
	setSequence(&c, seq) // Proton refuses a date of a series without one
	var stored events.AttendeeList
	if r != nil {
		var err error
		if stored, _, err = r.rowFields(); err != nil {
			return fail(err)
		}
		for _, p := range r.stored.Props() {
			if strings.EqualFold(p.Name, "COMMENT") {
				c.Items = append(c.Items, ical.Item{Prop: p})
			}
		}
	}
	c, list := pl.guests(c, status, stored)
	if r == nil {
		op, err := pl.createRow(c, list)
		return op, c, list, err
	}
	// Patch knows an ATTENDEE by its address alone and would keep the stored
	// lines: without the part, it writes the organizer's.
	parts := maps.Clone(r.parts)
	delete(parts, ical.Attendees)
	op, _, err := pl.updateRow(r, parts, c, list)
	return op, c, list, err
}

// aliasStatus is the alias's status on row r (nil: a new row) once c,
// written at stamp, is. An email written before the person's last answer
// never changes it. Else the file's counts, but for a NEEDS-ACTION that
// leaves the times as they were (changed is false).
func (pl *aliasPlanner) aliasStatus(r *row, c ical.Component, stamp time.Time, changed bool) (int, error) {
	line, _ := attendeeLine(c, pl.ev.Alias)
	file, before := statusOf(partstatOf(line)), stamp.Before(pl.ev.AnsweredAt)
	switch {
	case r == nil && before:
		return events.StatusNeedsAction, nil
	case r == nil, !before && (file != events.StatusNeedsAction || changed):
		return file, nil
	}
	return pl.served(r)
}

// served is the alias's status on the stored row r.
func (pl *aliasPlanner) served(r *row) (int, error) {
	acc, err := accountAs(r, pl.ev.Alias)
	if err != nil {
		return 0, err
	}
	return statusOf(acc.served()), nil
}

// dateStatus is aliasStatus for the date rid. Without a row, c written
// before the last answer waits for a new one, as the dates that answer
// reset; but one at the times the series has there asks nothing new, and
// starts from the status the date had, else from the series'.
func (pl *aliasPlanner) dateStatus(rid int64, c ical.Component, stamp time.Time) (int, error) {
	r := pl.dates[rid]
	status, err := pl.aliasStatus(r, c, stamp, r != nil && moved(r.stored, c))
	if err != nil || r != nil || status != events.StatusNeedsAction || pl.series.Name == "" {
		return status, err
	}
	if occ, ok := ical.OccurrenceAt(pl.series, rid); !ok || moved(occ, c) {
		return status, nil
	}
	if we, ok := recordedDate(pl.ev.Dates[rid], rid); ok {
		if stamp.Before(pl.ev.AnsweredAt) {
			return status, nil // that answer reset it
		}
		line, _ := attendeeLine(we.Comp, pl.ev.Alias)
		return statusOf(partstatOf(line)), nil
	}
	if pl.answer != nil {
		return *pl.answer, nil
	}
	return pl.served(pl.master) // without an answer planned, the series is its row's
}

// statusOf is the row status of a PARTSTAT; one Proton does not know is no
// answer yet.
func statusOf(partstat string) int {
	if a, ok := answerOf(partstat); ok {
		return a.Status()
	}
	return events.StatusNeedsAction
}

// guests is c with one ATTENDEE per address, each with its token, and their
// statuses: the alias's is given, the others' are their PARTSTATs. stored
// is the row's list, whose comments are kept.
func (pl *aliasPlanner) guests(c ical.Component, alias int, stored events.AttendeeList) (ical.Component, events.AttendeeList) {
	out := ical.Component{Name: c.Name}
	var list events.AttendeeList
	for _, it := range c.Items {
		if it.Comp != nil || !strings.EqualFold(it.Prop.Name, "ATTENDEE") {
			out.Items = append(out.Items, it)
			continue
		}
		email := calAddress(it.Prop.Value)
		a := events.Attendee{Token: attendeeToken(pl.ev.UID, email), Status: statusOf(partstatOf(it.Prop))}
		same := func(b events.Attendee) bool { return b.Token == a.Token }
		if email == "" || slices.ContainsFunc(list, same) {
			continue
		}
		if strings.EqualFold(email, pl.ev.Alias) {
			a.Status = alias
			name, _ := ical.Partstat(alias)
			it.Prop = it.Prop.WithParam("PARTSTAT", name)
		}
		if i := slices.IndexFunc(stored, same); i >= 0 {
			a.Comment = stored[i].Comment
		}
		it.Prop = it.Prop.WithParam("X-PM-TOKEN", a.Token)
		out.Items, list = append(out.Items, it), append(list, a)
	}
	return out, list
}

// createRow plans a new row: the calendar's default notifications and no
// colour, or for a date its series' own, as any new exception
// (planner.create), so that what the person set on the series holds for it.
func (pl *aliasPlanner) createRow(c ical.Component, list events.AttendeeList) (events.Op, error) {
	parts, _, err := ical.Patch(nil, c)
	if err != nil {
		return events.Op{}, asRefusal(err)
	}
	notifications := events.Null[events.NotificationList]()
	if pl.master != nil {
		if _, notifications, err = pl.storedNotifications(pl.master); err != nil {
			return events.Op{}, err
		}
	}
	sealed, err := cards.Seal(parts, cards.SealKeys{Signer: pl.d.Signer, CalendarPrimary: pl.d.CalendarPrimary})
	if err != nil {
		return events.Op{}, asRefusal(err)
	}
	return events.Op{Create: &events.Body{
		WireEvent: sealed, Notifications: notifications, Color: masterColor(pl.master), Attendees: list, IsOrganizer: new(0),
	}}, nil
}

// updateRow plans row r with the content c patched over parts, its colour
// and notifications re-sent. changed is false when no part changes. A row
// with a part pcb may not sign again is refused.
func (pl *aliasPlanner) updateRow(r *row, parts map[ical.PartKind][]byte, c ical.Component, list events.AttendeeList) (op events.Op, changed bool, err error) {
	if err := r.resignable(); err != nil {
		return events.Op{}, false, err
	}
	patched, changes, err := ical.Patch(parts, c)
	if err != nil {
		return events.Op{}, false, asRefusal(err)
	}
	_, notifications, err := pl.storedNotifications(r)
	if err != nil {
		return events.Op{}, false, err
	}
	sealed, err := pl.reseal(r, patched)
	if err != nil {
		return events.Op{}, false, err
	}
	return events.Op{Update: &events.Update{ID: r.ID, Body: events.Body{
		WireEvent: sealed, Notifications: notifications, Color: rowColor(r), Attendees: list, IsOrganizer: new(0),
	}}}, slices.Contains(mapValues(changes), true), nil
}

// resignable refuses a row with a part pcb may not sign again (the
// personal part aside, which is never sent).
func (r *row) resignable() error {
	for _, p := range r.Event.Parts {
		if p.Kind == cards.Personal {
			continue
		}
		if err := resignable(p); err != nil {
			return err
		}
	}
	return nil
}

// again plans row r as stored, its guests and their statuses included, but
// for a SEQUENCE of at least seq and, when cancelled, STATUS:CANCELLED. op
// is nil when the row already is so.
func (pl *aliasPlanner) again(r *row, seq int, cancelled bool) (op *events.Op, c ical.Component, list events.AttendeeList, err error) {
	c = r.stored.Clone()
	if cancelled {
		setProperty(&c, ical.Property{Name: "STATUS", Value: "CANCELLED"})
	}
	if stored, has := sequence(c); seq > stored || !has {
		setSequence(&c, max(seq, stored))
	}
	if list, _, err = r.rowFields(); err != nil {
		return nil, c, nil, err
	}
	planned, changed, err := pl.updateRow(r, r.parts, c, list)
	if err != nil || !changed {
		return nil, c, list, err
	}
	return &planned, c, list, nil
}

// restate is again on the date rid, v being its version.
func (pl *aliasPlanner) restate(rid int64, v store.AliasVersion, seq int) error {
	op, c, list, err := pl.again(pl.dates[rid], seq, v.Cancelled)
	if err != nil {
		return err
	}
	if op != nil {
		pl.ops[rid] = *op
	}
	pl.record(rid, v, c, list)
	return nil
}

// cancel applies a CANCEL: of the event with its dates when whole, but
// those written after it, and of the dates rids. The stored content and
// guests stay (the file may name none). A date no row holds is put back
// cancelled, when the series has a row.
func (pl *aliasPlanner) cancel(m aliasMail, whole bool, rids []int64) error {
	if whole {
		v := versionOf(m.In.Master.Comp, true)
		pl.ev.ChangedAt = v.Stamp
		floor := max(pl.floor, v.Sequence)
		if pl.master != nil {
			op, c, _, err := pl.again(pl.master, floor, true)
			if err != nil {
				return err
			}
			pl.head, pl.series, pl.floor, v.ICS = op, c, floor, seriesTimes(c)
		} else {
			v.Pending = true // never added, and not to be by an older request
		}
		pl.ev.Series = &v
		for rid, date := range pl.ev.Dates {
			date.Cancelled = date.Cancelled || !date.Stamp.After(v.Stamp)
			pl.ev.Dates[rid] = date
		}
		for _, rid := range sortedKeys(pl.dates) {
			if slices.Contains(rids, rid) {
				continue
			}
			date, ok := pl.ev.Dates[rid]
			if !ok { // a row the record does not know
				date = versionOf(pl.dates[rid].stored, true)
			}
			if err := pl.restate(rid, date, floor); err != nil {
				return err
			}
		}
		if pl.master != nil {
			if err := pl.restore(rids...); err != nil {
				return err
			}
		}
	}
	for _, rid := range rids {
		v := versionOf(m.In.Exceptions[rid].Comp, true)
		if pl.dates[rid] != nil {
			if err := pl.restate(rid, v, max(pl.floor, v.Sequence)); err != nil {
				return err
			}
			continue
		}
		if err := pl.cancelMissing(rid, v); err != nil {
			return err
		}
	}
	return nil
}

// cancelMissing cancels the date rid, which no row holds: what the record
// keeps of it, else the series' occurrence. Without either, or without a
// series' row, there is nothing to show: the version alone is recorded,
// against an older email and for the series to come.
func (pl *aliasPlanner) cancelMissing(rid int64, v store.AliasVersion) error {
	if pl.series.Name != "" {
		c, ok, err := pl.missing(rid)
		if err != nil {
			return err
		}
		if ok {
			setProperty(&c, ical.Property{Name: "STATUS", Value: "CANCELLED"})
			seq, _ := sequence(c)
			setSequence(&c, max(seq, v.Sequence))
			return pl.putDate(rid, c, v)
		}
	}
	if pl.ev.Dates == nil {
		pl.ev.Dates = map[int64]store.AliasVersion{}
	}
	v.Pending = true
	pl.ev.Dates[rid] = v
	return nil
}

// missing is the content of the date rid, which no row holds.
func (pl *aliasPlanner) missing(rid int64) (ical.Component, bool, error) {
	if we, ok := recordedDate(pl.ev.Dates[rid], rid); ok {
		return we.Comp, true, nil
	}
	c, ok := ical.OccurrenceAt(pl.series, rid)
	if ok && pl.answer == nil && pl.master != nil { // the stored lines: the statuses are the row's
		list, _, err := pl.master.rowFields()
		if err != nil {
			return c, false, err
		}
		applyStatuses(&c, list)
	}
	return c, ok, nil
}
