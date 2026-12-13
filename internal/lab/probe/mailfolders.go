package probe

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/lab/session"
)

// MailFolder is one folder's newest messages, as facts: no address and no
// subject leave it, only the test title a subject holds (pcb-e21 ...).
type MailFolder struct {
	Label    string        `json:"label"`
	Access   Access        `json:"access"`
	Total    int           `json:"total"`
	Messages []MailSummary `json:"messages"`
}

// MailSummary is one message row of a folder list.
type MailSummary struct {
	Time           time.Time `json:"time"`
	TestTitle      string    `json:"test_title,omitempty"`
	Unread         int       `json:"unread"`
	LabelIDs       []string  `json:"label_ids"`
	NumAttachments int       `json:"num_attachments"`
	SenderIsProton int       `json:"sender_is_proton"`
}

// mailLabels are Proton's system folders by label ID.
var mailLabels = []struct{ id, name string }{{"0", "inbox"}, {"4", "spam"}, {"3", "trash"}, {"5", "all-mail"}}

// testTitle is a pcb live-check title inside a subject.
var testTitle = regexp.MustCompile(`pcb-e2[01][ a-z0-9]*[a-z0-9]`)

// MailFolders lists at most limit messages of the inbox, spam, trash and
// all-mail folders, the newest first (GET /mail/v4/messages, metadata
// only: listing opens nothing and marks nothing read). Nothing is recorded.
func MailFolders(ctx context.Context, s *session.Session, limit int) ([]MailFolder, error) {
	hc, st := newRecorder()
	c, err := s.API(hc, nil)
	if err != nil {
		return nil, err
	}
	var out []MailFolder
	for _, l := range mailLabels {
		// Proton ignored Limit live (E21 16.0: every message came back):
		// the page is asked with Page and PageSize, and cut to limit here.
		q := url.Values{"LabelID": {l.id}, "Page": {"0"}, "PageSize": {fmt.Sprint(limit)}, "Sort": {"Time"}, "Desc": {"1"}}
		f := MailFolder{Label: l.name, Messages: []MailSummary{}}
		var raw json.RawMessage
		f.Access, raw, err = probeGet(ctx, c, st, nil, "mail-folders", "/mail/v4/messages", q, nil)
		if err != nil {
			return out, err
		}
		if !f.Access.Failed() {
			var body struct {
				Total    int
				Messages []struct {
					Time           int64
					Subject        string
					Unread         int
					LabelIDs       []string
					NumAttachments int
					Sender         struct{ IsProton int }
				}
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				return out, fmt.Errorf("decoding the %s list: %w", l.name, err)
			}
			f.Total = body.Total
			if len(body.Messages) > limit {
				body.Messages = body.Messages[:limit]
			}
			for _, m := range body.Messages {
				f.Messages = append(f.Messages, MailSummary{Time: time.Unix(m.Time, 0).UTC(), TestTitle: strings.TrimSpace(testTitle.FindString(m.Subject)),
					Unread: m.Unread, LabelIDs: m.LabelIDs, NumAttachments: m.NumAttachments, SenderIsProton: m.Sender.IsProton})
			}
		}
		out = append(out, f)
	}
	return out, nil
}
