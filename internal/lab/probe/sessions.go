package probe

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/session"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
)

// The sessions endpoints and their auth are as go-proton-api (MIT) uses
// them (auth.go: AuthSessions, AuthRevoke): GET /auth/v4/sessions and
// DELETE /auth/v4/sessions/{UID}, with the session's own access token and no
// extra scope. This is our own code on pcb's transport.
const sessionsPath = "/auth/v4/sessions"

// callTimeout bounds one HTTP round trip of a probe.
const callTimeout = 30 * time.Second

// SessionInfo is one session of the account, as structural facts only: the
// UID is redacted (session.RedactID), no token is ever read.
type SessionInfo struct {
	ID         string  `json:"id"`
	Created    string  `json:"created"` // UTC, RFC 3339
	ClientID   string  `json:"client_id"`
	ClientName string  `json:"client_name"`
	Revocable  bool    `json:"revocable"`
	Self       bool    `json:"self"`
	Revoke     *Answer `json:"revoke,omitempty"` // the DELETE's answer, when one was sent
	Left       string  `json:"left,omitempty"`   // why it was not revoked
	uid        string
}

// Line is the session's output line.
func (s SessionInfo) Line() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s created %s client %q (%q) revocable %v", s.ID, s.Created, s.ClientID, s.ClientName, s.Revocable)
	if s.Self {
		b.WriteString(", this session")
	}
	switch {
	case s.Revoke != nil:
		fmt.Fprintf(&b, "; revoke: %s", s.Revoke)
	case s.Left != "":
		fmt.Fprintf(&b, "; left: %s", s.Left)
	}
	return b.String()
}

// SessionsResult is one `probe sessions` run.
type SessionsResult struct {
	Sessions []SessionInfo `json:"sessions"`
	Revoked  bool          `json:"revoke_others"`
	Selected []string      `json:"revoke,omitempty"` // the --revoke IDs, as given
	After    *int          `json:"after,omitempty"`  // sessions listed after the revokes
	Failed   int           `json:"failed"`           // revokes Proton did not confirm
}

// Revoke says which sessions Sessions revokes: none (the zero value), every
// revocable one but its own (Others), or those whose UID starts with one of
// IDs (the 4 characters the listing prints).
type Revoke struct {
	Others bool
	IDs    []string
}

// Sessions lists the account's sessions and revokes those r selects (ruling
// L4: never its own), then lists them again. Each of r.IDs must name exactly
// one revocable session other than s's own, or nothing is revoked. A refused
// revoke is reported in its session's Revoke, not as an error.
func Sessions(ctx context.Context, s *session.Session, r Revoke) (SessionsResult, error) {
	hc, rec := newRecorder()
	c, err := s.API(hc, nil)
	if err != nil {
		return SessionsResult{}, err
	}
	res := SessionsResult{Revoked: r.Others, Selected: r.IDs}
	if res.Sessions, err = listSessions(ctx, c, s.UID); err != nil {
		return res, err
	}
	if !r.Others && len(r.IDs) == 0 {
		return res, nil
	}
	// Fail closed on our own session (ruling L4): it must be listed exactly
	// once, or nothing is revoked.
	self := 0
	for _, si := range res.Sessions {
		if si.Self {
			self++
		}
	}
	if self != 1 {
		return res, &exitcode.Error{Code: exitcode.Blocked,
			Err: fmt.Errorf("the listing holds this session %d time(s), not once: nothing revoked", self)}
	}
	chosen, err := selected(res.Sessions, r)
	if err != nil {
		return res, err
	}
	for i := range res.Sessions {
		si := &res.Sessions[i]
		switch {
		case si.Self:
			si.Left = "this session"
			continue
		case !chosen[i]:
			si.Left = "not selected"
			continue
		case si.uid == "":
			si.Left = "no UID"
			continue
		case !si.Revocable:
			si.Left = "not revocable"
			continue
		}
		var out struct{ Code int }
		var a Answer
		if err := c.Delete(ctx, sessionsPath+"/"+url.PathEscape(si.uid), &out); err != nil {
			a = revokeAnswer(err, *si)
		} else {
			a = Answer{Status: rec.status(), Code: out.Code}
		}
		si.Revoke = &a
		if !a.OK() {
			res.Failed++
		}
	}
	after, err := listSessions(ctx, c, s.UID)
	if err != nil {
		return res, err
	}
	n := len(after)
	res.After = &n
	return res, nil
}

// selected marks the sessions r selects. Each of r.IDs must match the start
// of exactly one session's UID, a revocable one that is not ours: else it
// is a usage error and nothing is revoked.
func selected(list []SessionInfo, r Revoke) (map[int]bool, error) {
	chosen := map[int]bool{}
	if r.Others {
		for i := range list {
			chosen[i] = true
		}
		return chosen, nil
	}
	for _, id := range r.IDs {
		id = strings.TrimSuffix(strings.TrimSpace(id), "…")
		var hits []int
		for i, si := range list {
			if id != "" && strings.HasPrefix(si.uid, id) {
				hits = append(hits, i)
			}
		}
		switch {
		case len(hits) != 1:
			return nil, &exitcode.Error{Code: exitcode.Usage,
				Err: fmt.Errorf("--revoke %q matches %d session(s), not one: nothing revoked", id, len(hits))}
		case list[hits[0]].Self:
			return nil, &exitcode.Error{Code: exitcode.Usage,
				Err: fmt.Errorf("--revoke %q is this session (use pcb-lab logout): nothing revoked", id)}
		case !list[hits[0]].Revocable:
			return nil, &exitcode.Error{Code: exitcode.Usage,
				Err: fmt.Errorf("--revoke %q is not revocable: nothing revoked", id)}
		}
		chosen[hits[0]] = true
	}
	return chosen, nil
}

// revokeAnswer is answerOf for a failed revoke of si: the error names the
// path, so the session's whole UID is replaced by its redacted ID.
func revokeAnswer(err error, si SessionInfo) Answer {
	a := answerOf(err)
	a.Note = strings.ReplaceAll(a.Note, url.PathEscape(si.uid), si.ID)
	return a
}

func listSessions(ctx context.Context, c *api.Client, self string) ([]SessionInfo, error) {
	var out struct{ Sessions []gpa.AuthSession }
	if err := c.Get(ctx, sessionsPath, nil, &out); err != nil {
		return nil, fmt.Errorf("listing the sessions: %w", err)
	}
	list := make([]SessionInfo, 0, len(out.Sessions))
	for _, a := range out.Sessions {
		list = append(list, SessionInfo{
			ID:         session.RedactID(a.UID),
			Created:    time.Unix(a.CreateTime, 0).UTC().Format(time.RFC3339),
			ClientID:   a.ClientID,
			ClientName: a.LocalizedClientName,
			Revocable:  bool(a.Revocable),
			Self:       a.UID == self,
			uid:        a.UID,
		})
	}
	return list, nil
}
