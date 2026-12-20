package notifications

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/mail"
	"strings"
	"sync"
	"text/template"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	pbmailer "ganigeorgiev.com/pocketbase/pocketbase/tools/mailer"

	"github.com/stone-age-io/helpdesk/internal/subjects"
)

// CollectionName is the PocketBase collection that stores editable
// templates. Single source of truth for migrations + routes + notifier.
const CollectionName = "notification_templates"

// SendLogCollectionName is the audit table written one-row-per-recipient
// by every Send call. Visible to admins in the SPA template editor.
const SendLogCollectionName = "notification_send_log"

// DedupeCollectionName backs SendIfFirst. The unique (event_type, ref, day)
// index is the race-free gate — an insert that violates the constraint
// means "another caller already fired this combination today."
const DedupeCollectionName = "notification_dedupe"

// Send log status values. Kept here so the notifier and the SPA agree on
// the strings without a separate constants file.
const (
	SendStatusSent    = "sent"
	SendStatusFailed  = "failed"
	SendStatusSkipped = "skipped"
)

// Delivery channels recorded on each send log row. "email" and "nats" are
// independent per-template channels; a single event can produce rows for both.
const (
	ChannelEmail = "email"
	ChannelNATS  = "nats"
)

// Publisher publishes a JSON event envelope to a subject, keyed by a
// Nats-Msg-Id for stream-side dedupe. It is implemented by natsx.Publisher;
// declaring it here (rather than importing natsx) keeps this package free of
// any NATS dependency and trivially testable with a fake. A nil Publisher on
// the Notifier disables the NATS channel — a clean no-op, mirroring how a nil
// Notifier disables everything.
type Publisher interface {
	Publish(ctx context.Context, subject string, data []byte, msgID string) error
}

// PayloadSummarizer is an optional interface payloads can implement to
// provide a one-line context snippet for the send log. TicketContext uses
// it to surface "#42 · Acme"; unimplemented payloads log an empty string.
type PayloadSummarizer interface {
	PayloadSummary() string
}

// Notifier renders a stored template against the supplied data and sends
// the resulting email via PocketBase's mail client. Send is fire-and-forget
// from the caller's perspective: it spawns a goroutine so a slow SMTP
// server never blocks the commit response. Errors are logged via slog and
// recorded in the send log.
//
// A nil Notifier is a valid no-op — Send returns immediately. This lets
// the helpdesk run without configuring SMTP at all.
type Notifier struct {
	app  core.App
	subj subjects.Subjects
	wg   sync.WaitGroup

	// pub is the outbound NATS channel, wired via SetPublisher once the broker
	// connects (main.go's OnServe). nil until then, and nil forever when NATS
	// is disabled or the connection/stream setup failed — either way the NATS
	// channel is a silent no-op.
	pub   Publisher
	pubMu sync.RWMutex
}

// New constructs a Notifier bound to the helpdesk's PocketBase app. The app
// supplies both the DB (to load template rows + write logs) and the mailer.
func New(app core.App) *Notifier {
	return &Notifier{app: app, subj: subjects.Default()}
}

// SetPublisher wires the outbound NATS channel. Called from main.go after the
// broker connects and the notification stream is ensured; before that (and
// whenever NATS is unavailable) pub stays nil and the channel no-ops. Safe on
// a nil Notifier.
func (n *Notifier) SetPublisher(p Publisher) {
	if n == nil {
		return
	}
	n.pubMu.Lock()
	n.pub = p
	n.pubMu.Unlock()
}

// publisher is the outbound channel, or nil. SetPublisher may run while events
// publish: main.go retries the stream setup in the background.
func (n *Notifier) publisher() Publisher {
	n.pubMu.RLock()
	defer n.pubMu.RUnlock()
	return n.pub
}

// Send dispatches the named event asynchronously. Errors during template
// load, render, or SMTP delivery are logged but never propagate back —
// notifications must not affect the success of the originating action.
func (n *Notifier) Send(eventType string, data any) {
	if n == nil {
		return
	}
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		n.dispatch(eventType, data)
	}()
}

// SendIfFirst is Send gated by a dedupe insert keyed on (eventType, refKey,
// today) — at most one email per key per UTC day. Machine-generated events
// (NATS ingest) use this so a flapping sensor produces one email, not fifty.
//
// The unique index on notification_dedupe is the source of truth — a second
// caller racing past the existence check still hits the constraint at
// insert time and is treated as a duplicate. No external locking.
func (n *Notifier) SendIfFirst(eventType, refKey string, data any) {
	if n == nil {
		return
	}
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		first, err := n.claimDedupe(eventType, refKey)
		if err != nil {
			slog.Warn("notifications dedupe insert failed; dropping to avoid double-send",
				"event_type", eventType, "ref", refKey, "err", err)
			return
		}
		if !first {
			return
		}
		n.dispatch(eventType, data)
	}()
}

// WaitInFlight blocks until all async Send/SendIfFirst goroutines have
// returned or the timeout elapses. Returns true if all goroutines finished,
// false if the timeout fired first. Wired into OnTerminate (and used by
// tests) so a deliver() waking after the DB closes never panics inside
// FindCollectionByNameOrId. Safe to call on a nil Notifier.
func (n *Notifier) WaitInFlight(timeout time.Duration) bool {
	if n == nil {
		return true
	}
	done := make(chan struct{})
	go func() {
		n.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// claimDedupe attempts to insert the (event_type, ref, day) tuple. Returns
// first=true when this insert won the race; first=false when a prior call
// already claimed the slot (unique-constraint violation). Any other error
// is returned to the caller and treated as a drop.
func (n *Notifier) claimDedupe(eventType, refKey string) (bool, error) {
	col, err := n.app.FindCollectionByNameOrId(DedupeCollectionName)
	if err != nil {
		return false, fmt.Errorf("find %s: %w", DedupeCollectionName, err)
	}
	rec := core.NewRecord(col)
	rec.Set("event_type", eventType)
	rec.Set("ref", refKey)
	rec.Set("day", todayUTC())
	if err := n.app.Save(rec); err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "unique") || strings.Contains(msg, "constraint") {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func todayUTC() string {
	return timeNowUTC().Format("2006-01-02")
}

// timeNowUTC is overridable for tests that need to drive the dedupe day
// boundary deterministically. Defaults to time.Now().UTC() in production.
var timeNowUTC = func() time.Time { return time.Now().UTC() }

// dispatch is the synchronous body of Send/SendIfFirst. It loads the template
// row once, then drives every enabled channel for the event independently — an
// email failure never suppresses the NATS publish or vice versa. Per-channel
// errors are logged (and recorded in the send log); nothing propagates, since
// notifications must not affect the originating action.
func (n *Notifier) dispatch(eventType string, data any) {
	rec, err := n.app.FindFirstRecordByFilter(CollectionName, "event_type = {:t}", dbx.Params{"t": eventType})
	if err != nil {
		slog.Error("notifications: load template failed", "event_type", eventType, "err", err)
		return
	}
	if rec.GetBool("enabled") {
		if err := n.deliverEmail(eventType, rec, data); err != nil {
			slog.Error("notifications email send failed", "event_type", eventType, "err", err)
		}
	}
	if rec.GetBool("publish_nats") {
		if err := n.publish(eventType, rec, data); err != nil {
			slog.Error("notifications publish failed", "event_type", eventType, "err", err)
		}
	}
}

// deliverEmail renders the template, resolves recipients, sends, and writes one
// send-log row per recipient. rec is the already-loaded template row; dispatch
// owns the load and the `enabled` gate.
func (n *Notifier) deliverEmail(eventType string, rec *core.Record, data any) error {
	recipients := n.resolveRecipients(eventType, rec, data)
	if len(recipients) == 0 {
		n.writeLog(eventType, rec.Id, "", SendStatusSkipped, "", ChannelEmail, summaryOf(data))
		return nil
	}

	subject, body, err := Render(rec.GetString("subject"), rec.GetString("body"), data)
	if err != nil {
		// Render failures apply to the whole batch — log one failure row
		// per recipient so the SPA can show "3 recipients · all failed".
		for _, r := range recipients {
			n.writeLog(eventType, rec.Id, r.Address, SendStatusFailed, truncErr(err.Error()), ChannelEmail, summaryOf(data))
		}
		return fmt.Errorf("render template %q: %w", eventType, err)
	}

	settings := n.app.Settings()
	msg := &pbmailer.Message{
		From: mail.Address{
			Address: settings.Meta.SenderAddress,
			Name:    settings.Meta.SenderName,
		},
		To:      recipients,
		Subject: subject,
		Text:    body,
	}
	sendErr := n.app.NewMailClient().Send(msg)
	status := SendStatusSent
	errMsg := ""
	if sendErr != nil {
		status = SendStatusFailed
		errMsg = truncErr(sendErr.Error())
	}
	for _, r := range recipients {
		n.writeLog(eventType, rec.Id, r.Address, status, errMsg, ChannelEmail, summaryOf(data))
	}
	if sendErr != nil {
		return fmt.Errorf("smtp send: %w", sendErr)
	}
	return nil
}

// publish marshals the fixed event envelope and publishes it to the
// customer-scoped outbound subject helpdesk.{customerCode}.evt.{event_type}.
// The send log records the subject as the destination. A nil publisher (NATS
// disabled or its setup failed) is a clean no-op with no log row — nothing was
// attempted. rec is the already-loaded template row (publish_nats gate is in
// dispatch).
func (n *Notifier) publish(eventType string, rec *core.Record, data any) error {
	pub := n.publisher()
	if pub == nil {
		return nil
	}
	ctx, ok := data.(TicketContext)
	if !ok {
		// Every built-in event is ticket-rooted, so this is defensive: a
		// non-ticket payload can't form a valid subject, so skip rather than
		// publish garbage.
		n.writeLog(eventType, rec.Id, "", SendStatusSkipped, "", ChannelNATS, summaryOf(data))
		return nil
	}
	if ctx.CustomerCode == "" {
		// No tenant token, so no subject. Deliberately not falling back to the
		// customer id: see the CustomerCode comment on TicketContext. The reason
		// is recorded on the send log row so an operator can find every event a
		// missing code cost them, rather than inferring it from silence.
		slog.Warn("notifications: customer has no code — set customers.code to publish this event",
			"event", eventType, "customer", ctx.Customer, "ref", rec.Id)
		n.writeLog(eventType, rec.Id, "", SendStatusSkipped, "customer has no code", ChannelNATS, summaryOf(data))
		return nil
	}
	subject := n.subj.EventSubject(ctx.CustomerCode, eventType)
	env := ctx.toEnvelope(eventType, timeNowUTC().Format(time.RFC3339))
	payload, err := json.Marshal(env)
	if err != nil {
		n.writeLog(eventType, rec.Id, subject, SendStatusFailed, truncErr(err.Error()), ChannelNATS, summaryOf(data))
		return fmt.Errorf("marshal envelope %q: %w", eventType, err)
	}
	msgID := eventType + ":" + ctx.occurrenceKey
	pubErr := pub.Publish(context.Background(), subject, payload, msgID)
	status, errMsg := SendStatusSent, ""
	if pubErr != nil {
		status, errMsg = SendStatusFailed, truncErr(pubErr.Error())
	}
	n.writeLog(eventType, rec.Id, subject, status, errMsg, ChannelNATS, summaryOf(data))
	if pubErr != nil {
		return fmt.Errorf("publish %q: %w", eventType, pubErr)
	}
	return nil
}

// resolveRecipients expands the stored Recipients spec into a concrete
// address list. Missing/empty JSON in the template row falls back to the
// event type's compiled-in default.
func (n *Notifier) resolveRecipients(eventType string, rec *core.Record, data any) []mail.Address {
	spec := parseRecipients(rec.GetString("recipients"))
	if spec == nil {
		def := DefaultRecipients(eventType)
		spec = &def
	}
	return n.resolveSpec(*spec, data)
}

// resolveSpec is the inner workhorse — (recipients spec + payload) →
// concrete dedup'd addresses.
func (n *Notifier) resolveSpec(spec Recipients, data any) []mail.Address {
	// Dedupe by lowercased address so requester == extra == staff member
	// doesn't produce multiple log rows for the same person.
	seen := map[string]bool{}
	out := []mail.Address{}
	add := func(addr string) {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			return
		}
		key := strings.ToLower(addr)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, mail.Address{Address: addr})
	}

	if spec.Requester {
		if p, ok := data.(RequesterEmailProvider); ok {
			add(p.RequesterEmail())
		}
	}
	if spec.Assignee {
		if p, ok := data.(AssigneeEmailProvider); ok {
			add(p.AssigneeEmail())
		}
	}
	if spec.AllStaff {
		for _, addr := range n.loadStaffEmails() {
			add(addr)
		}
	}
	for _, e := range spec.Extras {
		add(e)
	}
	return out
}

func parseRecipients(raw string) *Recipients {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil
	}
	var r Recipients
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		slog.Warn("notifications recipients parse failed; falling back to default", "err", err)
		return nil
	}
	return &r
}

// loadStaffEmails fetches every active staff member's email address. Once
// per Send; the staff pool is tiny.
func (n *Notifier) loadStaffEmails() []string {
	rows, err := n.app.FindRecordsByFilter("staff", "active = true", "email", 0, 0)
	if err != nil {
		slog.Warn("notifications could not list staff", "err", err)
		return nil
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		if email := r.GetString("email"); email != "" {
			out = append(out, email)
		}
	}
	return out
}

// writeLog inserts one notification_send_log row. Best-effort — log-write
// errors slog and continue so the underlying send doesn't get masked by an
// audit-table problem. channel is ChannelEmail or ChannelNATS; for NATS rows
// the recipient column holds the destination subject.
func (n *Notifier) writeLog(eventType, templateID, recipient, status, errMsg, channel, summary string) {
	col, err := n.app.FindCollectionByNameOrId(SendLogCollectionName)
	if err != nil {
		slog.Warn("send log collection missing", "err", err)
		return
	}
	rec := core.NewRecord(col)
	rec.Set("event_type", eventType)
	if templateID != "" {
		rec.Set("template", templateID)
	}
	rec.Set("recipient", recipient)
	rec.Set("status", status)
	rec.Set("error", errMsg)
	rec.Set("channel", channel)
	rec.Set("payload_summary", summary)
	if err := n.app.Save(rec); err != nil {
		slog.Warn("send log write failed", "err", err)
	}
}

// PruneSendLog deletes rows older than the cutoff. Wired into a daily cron
// in cmd/helpdesk/main.go to keep the table bounded.
func (n *Notifier) PruneSendLog(olderThan string) (int, error) {
	return n.pruneCollection(SendLogCollectionName, "created < {:cutoff}", olderThan)
}

// PruneDedupe deletes dedupe rows older than the cutoff. The dedupe gate is
// only meaningful for ~one day; keeping the same retention window as the
// send log gives a generous safety margin without growing the table.
func (n *Notifier) PruneDedupe(olderThan string) (int, error) {
	return n.pruneCollection(DedupeCollectionName, "created < {:cutoff}", olderThan)
}

func (n *Notifier) pruneCollection(collection, filter, cutoff string) (int, error) {
	if n == nil {
		return 0, nil
	}
	rows, err := n.app.FindRecordsByFilter(collection, filter, "", 0, 0, dbx.Params{"cutoff": cutoff})
	if err != nil {
		return 0, fmt.Errorf("list aged rows in %s: %w", collection, err)
	}
	deleted := 0
	for _, r := range rows {
		if err := n.app.Delete(r); err != nil {
			slog.Warn("prune failed for row", "collection", collection, "id", r.Id, "err", err)
			continue
		}
		deleted++
	}
	return deleted, nil
}

func summaryOf(data any) string {
	if p, ok := data.(PayloadSummarizer); ok {
		return p.PayloadSummary()
	}
	return ""
}

func truncErr(s string) string {
	const max = 500
	if len(s) <= max {
		return s
	}
	return s[:max]
}

// Render parses and executes both subject and body against data. It is the
// same code path used by the live Send and by the admin PATCH handler
// (which calls ValidateTemplates first to catch syntax errors before save).
func Render(subjectSrc, bodySrc string, data any) (subject, body string, err error) {
	funcs := FuncMap()
	subjTmpl, err := template.New("subject").Funcs(funcs).Parse(subjectSrc)
	if err != nil {
		return "", "", fmt.Errorf("parse subject: %w", err)
	}
	bodyTmpl, err := template.New("body").Funcs(funcs).Parse(bodySrc)
	if err != nil {
		return "", "", fmt.Errorf("parse body: %w", err)
	}
	var sbuf, bbuf bytes.Buffer
	if err := subjTmpl.Execute(&sbuf, data); err != nil {
		return "", "", fmt.Errorf("execute subject: %w", err)
	}
	if err := bodyTmpl.Execute(&bbuf, data); err != nil {
		return "", "", fmt.Errorf("execute body: %w", err)
	}
	return strings.TrimSpace(sbuf.String()), bbuf.String(), nil
}

// ValidateTemplates returns the first parse error encountered while
// compiling subject and body. Used by the admin PATCH handler to reject
// malformed input with a useful message before persisting. Bad field
// references ({{.NotAField}}) are not caught here — those surface only at
// render time and end up in the slog stream and send log.
func ValidateTemplates(subject, body string) error {
	funcs := FuncMap()
	if _, err := template.New("subject").Funcs(funcs).Parse(subject); err != nil {
		return fmt.Errorf("subject: %w", err)
	}
	if _, err := template.New("body").Funcs(funcs).Parse(body); err != nil {
		return fmt.Errorf("body: %w", err)
	}
	return nil
}
