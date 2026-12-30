package ingest

import (
	"sync/atomic"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase"
	"ganigeorgiev.com/pocketbase/pocketbase/core"

	"github.com/stone-age-io/helpdesk/internal/notifications"
	"github.com/stone-age-io/helpdesk/internal/subjects"
	"github.com/stone-age-io/helpdesk/internal/testutil"
	"github.com/stone-age-io/helpdesk/internal/tickets"
)

func setup(t *testing.T) (*pocketbase.PocketBase, *Consumer, *core.Record) {
	t.Helper()
	app := testutil.SetupApp(t)
	tickets.Register(app)

	col, _ := app.FindCollectionByNameOrId("customers")
	customer := core.NewRecord(col)
	customer.Set("name", "Acme Corp")
	customer.Set("active", true)
	// The tenant token on subject token 2 (ADR 0002). platform_org_id is set too
	// so a test that regressed to resolving by it would still fail: the two must
	// not be interchangeable.
	customer.Set("code", "acme")
	customer.Set("platform_org_id", "org123")
	if err := app.Save(customer); err != nil {
		t.Fatalf("save customer: %v", err)
	}

	// js is nil — Project never touches the broker.
	c := New(app, nil, "HELPDESK_EVENTS", "helpdesk-ingest", subjects.Default())
	return app, c, customer
}

func countTickets(t *testing.T, app core.App) int {
	t.Helper()
	rows, err := app.FindRecordsByFilter("tickets", "", "", 0, 0)
	if err != nil {
		t.Fatalf("list tickets: %v", err)
	}
	return len(rows)
}

func TestProjectCreatesTicketWithProvenance(t *testing.T) {
	app, c, customer := setup(t)

	out := c.Project("helpdesk.acme.cmd.tickets.create",
		[]byte(`{"title":"pump fault","body":"overcurrent","priority":"high","thing_note":"pump-7","location_note":"line-3"}`))
	if out != Ack {
		t.Fatalf("Project = %v, want Ack", out)
	}

	rec, err := app.FindFirstRecordByFilter("tickets", "source = 'nats'")
	if err != nil {
		t.Fatalf("ticket not created: %v", err)
	}
	if got := rec.GetString("customer"); got != customer.Id {
		t.Errorf("customer: got %q, want %q", got, customer.Id)
	}
	if got := rec.GetString("origin_subject"); got != "helpdesk.acme.cmd.tickets.create" {
		t.Errorf("origin_subject: got %q", got)
	}
	if got := rec.GetString("priority"); got != "high" {
		t.Errorf("priority: got %q", got)
	}
	if got := rec.GetInt("number"); got != 1 {
		t.Errorf("ticket number hook did not fire: number=%d", got)
	}
	if got := rec.GetString("status"); got != "open" {
		t.Errorf("status default: got %q", got)
	}
	// Provenance is now structured fields, not folded into the body.
	if got := rec.GetString("body"); got != "overcurrent" {
		t.Errorf("body: got %q, want %q", got, "overcurrent")
	}
	if got := rec.GetString("thing_note"); got != "pump-7" {
		t.Errorf("thing_note: got %q, want pump-7", got)
	}
	if got := rec.GetString("location_note"); got != "line-3" {
		t.Errorf("location_note: got %q, want line-3", got)
	}
}

func TestProjectResolvesCategoryByKey(t *testing.T) {
	app, c, _ := setup(t)

	catCol, _ := app.FindCollectionByNameOrId("ticket_categories")
	cat := core.NewRecord(catCol)
	cat.Set("name", "Pumps")
	cat.Set("key", "pumps")
	cat.Set("active", true)
	if err := app.Save(cat); err != nil {
		t.Fatalf("seed category: %v", err)
	}

	// Known key → classified.
	if out := c.Project("helpdesk.acme.cmd.tickets.create",
		[]byte(`{"title":"a","category":"pumps"}`)); out != Ack {
		t.Fatalf("known category: %v", out)
	}
	rec, err := app.FindFirstRecordByFilter("tickets", "title = 'a'")
	if err != nil {
		t.Fatalf("ticket: %v", err)
	}
	if got := rec.GetString("category"); got != cat.Id {
		t.Errorf("category: got %q, want %q", got, cat.Id)
	}

	// Unknown key → created but unclassified (no drop, no error).
	if out := c.Project("helpdesk.acme.cmd.tickets.create",
		[]byte(`{"title":"b","category":"nonexistent"}`)); out != Ack {
		t.Fatalf("unknown category: %v", out)
	}
	rec2, err := app.FindFirstRecordByFilter("tickets", "title = 'b'")
	if err != nil {
		t.Fatalf("ticket b: %v", err)
	}
	if got := rec2.GetString("category"); got != "" {
		t.Errorf("unknown category should leave ticket unclassified, got %q", got)
	}
}

func TestProjectUnknownOrgAcksWithoutTicket(t *testing.T) {
	app, c, _ := setup(t)
	out := c.Project("helpdesk.other-org.cmd.tickets.create", []byte(`{"title":"x"}`))
	if out != Ack {
		t.Fatalf("unknown org: got %v, want Ack (operator maps later; no redelivery storm)", out)
	}
	if n := countTickets(t, app); n != 0 {
		t.Errorf("unknown org created %d tickets", n)
	}
}

func TestProjectDedupeKeyIsIdempotent(t *testing.T) {
	app, c, _ := setup(t)
	payload := []byte(`{"title":"pump fault","dedupe_key":"pump-7-overcurrent"}`)

	if out := c.Project("helpdesk.acme.cmd.tickets.create", payload); out != Ack {
		t.Fatalf("first: %v", out)
	}
	if out := c.Project("helpdesk.acme.cmd.tickets.create", payload); out != Ack {
		t.Fatalf("second: %v", out)
	}
	if n := countTickets(t, app); n != 1 {
		t.Errorf("dedupe failed: %d tickets", n)
	}
}

// TestProjectDedupeKeyIsPerCustomer: two tenants' publishers choose keys
// independently, so the same key from a second customer is a new ticket, not a
// redelivery to be acked away (migration 1830000000).
func TestProjectDedupeKeyIsPerCustomer(t *testing.T) {
	app, c, _ := setup(t)
	col, _ := app.FindCollectionByNameOrId("customers")
	globex := core.NewRecord(col)
	globex.Set("name", "Globex")
	globex.Set("active", true)
	globex.Set("code", "globex")
	if err := app.Save(globex); err != nil {
		t.Fatalf("save globex: %v", err)
	}

	payload := []byte(`{"title":"pump fault","dedupe_key":"pump-7-overcurrent"}`)
	if out := c.Project("helpdesk.acme.cmd.tickets.create", payload); out != Ack {
		t.Fatalf("acme: %v", out)
	}
	if out := c.Project("helpdesk.globex.cmd.tickets.create", payload); out != Ack {
		t.Fatalf("globex: %v", out)
	}
	rows, err := app.FindRecordsByFilter("tickets", "customer = {:c}", "", 0, 0,
		map[string]any{"c": globex.Id})
	if err != nil || len(rows) != 1 {
		t.Fatalf("globex's ticket was swallowed by acme's key: %d rows, err %v", len(rows), err)
	}
	if n := countTickets(t, app); n != 2 {
		t.Errorf("want one ticket per customer, got %d", n)
	}
}

func TestProjectRejectsGarbage(t *testing.T) {
	app, c, _ := setup(t)
	cases := map[string][2]string{
		"bad json":         {"helpdesk.acme.cmd.tickets.create", `{"title":`},
		"missing title":    {"helpdesk.acme.cmd.tickets.create", `{"body":"no title"}`},
		"unknown verb":     {"helpdesk.acme.cmd.tickets.resolve", `{"title":"x"}`},
		"unparseable":      {"helpdesk.cmd.tickets", `{"title":"x"}`},
		"invalid priority": {"helpdesk.acme.cmd.tickets.create", `{"title":"prio","priority":"catastrophic"}`},
	}
	for name, c2 := range cases {
		if out := c.Project(c2[0], []byte(c2[1])); out != Ack {
			t.Errorf("%s: got %v, want Ack (terminal, no redelivery)", name, out)
		}
	}
	// Only the invalid-priority case creates a ticket (clamped to normal).
	rec, err := app.FindFirstRecordByFilter("tickets", "title = 'prio'")
	if err != nil {
		t.Fatalf("clamped-priority ticket missing: %v", err)
	}
	if got := rec.GetString("priority"); got != "normal" {
		t.Errorf("priority clamp: got %q, want normal", got)
	}
	if n := countTickets(t, app); n != 1 {
		t.Errorf("garbage created tickets: %d total", n)
	}
}

func TestProjectResolvesLocationByCode(t *testing.T) {
	app, c, customer := setup(t)

	locCol, _ := app.FindCollectionByNameOrId("locations")
	loc := core.NewRecord(locCol)
	loc.Set("customer", customer.Id)
	loc.Set("code", "BLDG-C")
	loc.Set("name", "Acme HQ - Bldg C")
	if err := app.Save(loc); err != nil {
		t.Fatalf("seed location: %v", err)
	}

	// Matching code → the structured relation is set.
	if out := c.Project("helpdesk.acme.cmd.tickets.create",
		[]byte(`{"title":"a","location_code":"BLDG-C"}`)); out != Ack {
		t.Fatalf("matching code: %v", out)
	}
	recA, err := app.FindFirstRecordByFilter("tickets", "title = 'a'")
	if err != nil {
		t.Fatalf("ticket a: %v", err)
	}
	if got := recA.GetString("location"); got != loc.Id {
		t.Errorf("location relation: got %q, want %q", got, loc.Id)
	}

	// Unknown code → no relation; the code is kept as a breadcrumb in the note.
	if out := c.Project("helpdesk.acme.cmd.tickets.create",
		[]byte(`{"title":"b","location_code":"NOPE"}`)); out != Ack {
		t.Fatalf("unknown code: %v", out)
	}
	recB, err := app.FindFirstRecordByFilter("tickets", "title = 'b'")
	if err != nil {
		t.Fatalf("ticket b: %v", err)
	}
	if got := recB.GetString("location"); got != "" {
		t.Errorf("unknown code should leave location empty, got %q", got)
	}
	if got := recB.GetString("location_note"); got != "NOPE" {
		t.Errorf("unknown-code breadcrumb: got %q, want NOPE", got)
	}

	// Free-text location wins the note even alongside an unresolved code.
	if out := c.Project("helpdesk.acme.cmd.tickets.create",
		[]byte(`{"title":"cc","location_note":"rear dock","location_code":"NOPE"}`)); out != Ack {
		t.Fatalf("freetext+code: %v", out)
	}
	recC, _ := app.FindFirstRecordByFilter("tickets", "title = 'cc'")
	if got := recC.GetString("location_note"); got != "rear dock" {
		t.Errorf("free-text should win location_note: got %q, want 'rear dock'", got)
	}

	// Case-folded (ADR 0003 rule 3). A publisher's `bldg-c` must find the
	// catalog's `BLDG-C` rather than silently becoming a note and costing the
	// ticket its reporting axis.
	if out := c.Project("helpdesk.acme.cmd.tickets.create",
		[]byte(`{"title":"d","location_code":"bldg-c"}`)); out != Ack {
		t.Fatalf("case-mismatched code: %v", out)
	}
	recD, err := app.FindFirstRecordByFilter("tickets", "title = 'd'")
	if err != nil {
		t.Fatalf("ticket d: %v", err)
	}
	if got := recD.GetString("location"); got != loc.Id {
		t.Errorf("case-mismatched code should resolve: got %q, want %q", got, loc.Id)
	}
	if got := recD.GetString("location_note"); got != "" {
		t.Errorf("resolved code leaves no breadcrumb, got %q", got)
	}
}

func TestProjectResolvesThingByCode(t *testing.T) {
	app, c, customer := setup(t)

	thingCol, _ := app.FindCollectionByNameOrId("things")
	thing := core.NewRecord(thingCol)
	thing.Set("customer", customer.Id)
	thing.Set("code", "PUMP-7")
	thing.Set("name", "Line 3 Feed Pump")
	if err := app.Save(thing); err != nil {
		t.Fatalf("seed thing: %v", err)
	}

	// Matching code → the structured relation is set.
	if out := c.Project("helpdesk.acme.cmd.tickets.create",
		[]byte(`{"title":"a","thing_code":"PUMP-7"}`)); out != Ack {
		t.Fatalf("matching code: %v", out)
	}
	recA, err := app.FindFirstRecordByFilter("tickets", "title = 'a'")
	if err != nil {
		t.Fatalf("ticket a: %v", err)
	}
	if got := recA.GetString("thing"); got != thing.Id {
		t.Errorf("thing relation: got %q, want %q", got, thing.Id)
	}

	// Unknown code → no relation; the code is kept as a breadcrumb in the note.
	if out := c.Project("helpdesk.acme.cmd.tickets.create",
		[]byte(`{"title":"b","thing_code":"NOPE"}`)); out != Ack {
		t.Fatalf("unknown code: %v", out)
	}
	recB, err := app.FindFirstRecordByFilter("tickets", "title = 'b'")
	if err != nil {
		t.Fatalf("ticket b: %v", err)
	}
	if got := recB.GetString("thing"); got != "" {
		t.Errorf("unknown code should leave thing empty, got %q", got)
	}
	if got := recB.GetString("thing_note"); got != "NOPE" {
		t.Errorf("unknown-code breadcrumb: got %q, want NOPE", got)
	}

	// Free-text thing wins the note even alongside an unresolved code.
	if out := c.Project("helpdesk.acme.cmd.tickets.create",
		[]byte(`{"title":"cc","thing_note":"the big pump","thing_code":"NOPE"}`)); out != Ack {
		t.Fatalf("freetext+code: %v", out)
	}
	recC, _ := app.FindFirstRecordByFilter("tickets", "title = 'cc'")
	if got := recC.GetString("thing_note"); got != "the big pump" {
		t.Errorf("free-text should win thing_note: got %q, want 'the big pump'", got)
	}

	// A resolved thing must NOT backfill the ticket's location, even though the
	// thing has one. The two resolvers stay independent; inference is UI work.
	locCol, _ := app.FindCollectionByNameOrId("locations")
	loc := core.NewRecord(locCol)
	loc.Set("customer", customer.Id)
	loc.Set("name", "Plant Floor")
	if err := app.Save(loc); err != nil {
		t.Fatalf("seed location: %v", err)
	}
	thing.Set("location", loc.Id)
	if err := app.Save(thing); err != nil {
		t.Fatalf("update thing: %v", err)
	}
	if out := c.Project("helpdesk.acme.cmd.tickets.create",
		[]byte(`{"title":"dd","thing_code":"PUMP-7"}`)); out != Ack {
		t.Fatalf("placed thing: %v", out)
	}
	recD, _ := app.FindFirstRecordByFilter("tickets", "title = 'dd'")
	if got := recD.GetString("location"); got != "" {
		t.Errorf("resolved thing should not backfill ticket location, got %q", got)
	}

	// Case-folded (ADR 0003 rule 3), same contract as the location resolver.
	if out := c.Project("helpdesk.acme.cmd.tickets.create",
		[]byte(`{"title":"ee","thing_code":"pump-7"}`)); out != Ack {
		t.Fatalf("case-mismatched code: %v", out)
	}
	recE, _ := app.FindFirstRecordByFilter("tickets", "title = 'ee'")
	if got := recE.GetString("thing"); got != thing.Id {
		t.Errorf("case-mismatched code should resolve: got %q, want %q", got, thing.Id)
	}
}

// The subject's tenant token resolves to a customer regardless of case. The
// platform mints organization codes lowercase (ADR 0002 rule 1), so this guards
// the hand-typed side: `customers.code` is entered by an operator, and a
// mismatch would send every machine-filed ticket for that tenant down the
// unmapped-org path, which warns and ACKS — unrecoverable, and silent to the
// publisher.
func TestProjectResolvesCustomerCodeIgnoringCase(t *testing.T) {
	app, c, _ := setup(t)

	if out := c.Project("helpdesk.ACME.cmd.tickets.create",
		[]byte(`{"title":"shouty tenant token"}`)); out != Ack {
		t.Fatalf("Project = %v, want Ack", out)
	}
	if n := countTickets(t, app); n != 1 {
		t.Fatalf("case-mismatched org token dropped the ticket: %d created, want 1", n)
	}
	rec, err := app.FindFirstRecordByFilter("tickets", "title = 'shouty tenant token'")
	if err != nil {
		t.Fatalf("ticket: %v", err)
	}
	if got := rec.GetString("source"); got != "nats" {
		t.Errorf("source: got %q, want nats", got)
	}
}

// The subject's org token is changing shape: it has always been the platform's
// PocketBase org id, and under ADR 0002 it is the organization code.
//
// The transition is over: the platform_org_id fallback is gone, and this pins
// that it stays gone. The harness customer carries BOTH a code and a
// platform_org_id, so a regression that reinstated the fallback — or resolved
// against the wrong column outright — fails the second subtest instead of
// quietly widening what the subject means.
func TestProjectResolvesCustomerByCodeOnly(t *testing.T) {
	app, c, customer := setup(t)

	t.Run("the organization code resolves", func(t *testing.T) {
		subject := "helpdesk.acme.cmd.tickets.create"
		if out := c.Project(subject, []byte(`{"title":"by-code"}`)); out != Ack {
			t.Fatalf("Project = %v, want Ack", out)
		}
		rec, err := app.FindFirstRecordByFilter("tickets", "title = 'by-code'")
		if err != nil {
			t.Fatalf("ticket not created: %v", err)
		}
		if got := rec.GetString("customer"); got != customer.Id {
			t.Errorf("customer: got %q, want %q", got, customer.Id)
		}
		if got := rec.GetString("origin_subject"); got != subject {
			t.Errorf("origin_subject: got %q, want %q", got, subject)
		}
	})

	t.Run("the platform org id no longer resolves", func(t *testing.T) {
		before := countTickets(t, app)
		// "org123" IS this customer's platform_org_id. It must not be a tenant
		// token: one subject position resolving against two columns is the
		// ambiguity ADR 0002 removed.
		if out := c.Project("helpdesk.org123.cmd.tickets.create", []byte(`{"title":"by-id"}`)); out != Ack {
			t.Fatalf("Project = %v, want Ack", out)
		}
		if after := countTickets(t, app); after != before {
			t.Errorf("ticket count changed %d -> %d; platform_org_id still resolves as a tenant token", before, after)
		}
	})
}

// A code belonging to no customer is an unmapped org: acked, not retried, and
// no ticket.
func TestProjectUnknownCodeAcksWithoutTicket(t *testing.T) {
	app, c, _ := setup(t)

	before := countTickets(t, app)
	if out := c.Project("helpdesk.not-a-tenant.cmd.tickets.create", []byte(`{"title":"x"}`)); out != Ack {
		t.Fatalf("Project = %v, want Ack", out)
	}
	if after := countTickets(t, app); after != before {
		t.Errorf("ticket count changed %d -> %d, want no ticket", before, after)
	}
}

// TestProjectDedupeKeyReleasedWhenDone: a stable key from a flapping source
// suppresses only while its ticket is open. Once resolved or closed, the next
// occurrence is a new problem and gets a new ticket.
func TestProjectDedupeKeyReleasedWhenDone(t *testing.T) {
	for _, status := range []string{"resolved", "closed"} {
		t.Run(status, func(t *testing.T) {
			app, c, _ := setup(t)
			payload := []byte(`{"title":"pump fault","dedupe_key":"pump-7-overcurrent"}`)

			if out := c.Project("helpdesk.acme.cmd.tickets.create", payload); out != Ack {
				t.Fatalf("first: %v", out)
			}
			first, err := app.FindFirstRecordByFilter("tickets", "dedupe_key = 'pump-7-overcurrent'")
			if err != nil {
				t.Fatalf("first ticket: %v", err)
			}
			first.Set("status", status)
			if err := app.Save(first); err != nil {
				t.Fatalf("set %s: %v", status, err)
			}

			if out := c.Project("helpdesk.acme.cmd.tickets.create", payload); out != Ack {
				t.Fatalf("after %s: %v", status, out)
			}
			if n := countTickets(t, app); n != 2 {
				t.Fatalf("after %s: got %d tickets, want a new one (2)", status, n)
			}
			second, err := app.FindFirstRecordByFilter("tickets", "dedupe_key = 'pump-7-overcurrent'")
			if err != nil {
				t.Fatalf("second ticket should hold the key: %v", err)
			}
			if second.Id == first.Id || second.GetInt("repeat_count") != 0 {
				t.Errorf("want a fresh ticket holding the key, got %s with repeat_count %d",
					second.Id, second.GetInt("repeat_count"))
			}
		})
	}
}

// TestProjectRepeatWhileOpenIsCounted: the same key while the ticket is open
// opens nothing, counts the repeat on the ticket, and mails nobody.
func TestProjectRepeatWhileOpenIsCounted(t *testing.T) {
	app, c, _ := setup(t)
	n := notifications.New(app)
	t.Cleanup(func() { n.WaitInFlight(5 * time.Second) })
	notifications.RegisterHooks(app, n)
	var mails atomic.Int32
	app.OnMailerSend().BindFunc(func(e *core.MailerEvent) error {
		mails.Add(1)
		return nil // swallow, as the notification tests do
	})
	sendLogs := func() int {
		t.Helper()
		n.WaitInFlight(5 * time.Second)
		rows, err := app.FindRecordsByFilter(notifications.SendLogCollectionName, "", "", 0, 0)
		if err != nil {
			t.Fatalf("list send log: %v", err)
		}
		return len(rows)
	}

	payload := []byte(`{"title":"pump fault","dedupe_key":"pump-7-overcurrent"}`)
	if out := c.Project("helpdesk.acme.cmd.tickets.create", payload); out != Ack {
		t.Fatalf("first: %v", out)
	}
	// ticket.created must have logged, or "nothing more was logged" below
	// would prove nothing.
	logsBefore, mailsBefore := sendLogs(), mails.Load()
	if logsBefore == 0 {
		t.Fatal("precondition: ticket.created wrote no send log")
	}

	for want := 1; want <= 2; want++ {
		if out := c.Project("helpdesk.acme.cmd.tickets.create", payload); out != Ack {
			t.Fatalf("repeat %d: %v", want, out)
		}
		rec, err := app.FindFirstRecordByFilter("tickets", "dedupe_key = 'pump-7-overcurrent'")
		if err != nil {
			t.Fatalf("ticket: %v", err)
		}
		if got := rec.GetInt("repeat_count"); got != want {
			t.Errorf("repeat_count: got %d, want %d", got, want)
		}
		if rec.GetDateTime("last_repeat_at").IsZero() {
			t.Error("last_repeat_at not stamped")
		}
	}
	if got := countTickets(t, app); got != 1 {
		t.Errorf("repeats while open created tickets: %d, want 1", got)
	}
	if got := sendLogs(); got != logsBefore {
		t.Errorf("counting a repeat notified: send log %d → %d", logsBefore, got)
	}
	if got := mails.Load(); got != mailsBefore {
		t.Errorf("counting a repeat sent mail: %d → %d", mailsBefore, got)
	}
}

// ADR 0011 rule 3: a ticket with no org in its subject is from the helpdesk's
// own organization, filed under nats.org_code by the same customers.code
// match, ignoring case. An imported ticket beside it still goes to its own
// customer.
func TestProjectFilesARelativeTicketUnderTheHomeOrg(t *testing.T) {
	app, _, acme := setup(t)

	col, _ := app.FindCollectionByNameOrId("customers")
	home := core.NewRecord(col)
	home.Set("name", "Operator Inc")
	home.Set("active", true)
	home.Set("code", "operator")
	if err := app.Save(home); err != nil {
		t.Fatalf("save home customer: %v", err)
	}
	c := New(app, nil, "HELPDESK_EVENTS", "helpdesk-ingest", subjects.Default().WithOrg("OPERATOR"))

	if out := c.Project("helpdesk.cmd.tickets.create", []byte(`{"title":"printer on fire"}`)); out != Ack {
		t.Fatalf("relative: Project = %v, want Ack", out)
	}
	if out := c.Project("helpdesk.acme.cmd.tickets.create", []byte(`{"title":"pump fault"}`)); out != Ack {
		t.Fatalf("scoped: Project = %v, want Ack", out)
	}

	for title, want := range map[string]string{"printer on fire": home.Id, "pump fault": acme.Id} {
		rec, err := app.FindFirstRecordByFilter("tickets", "title = {:t}", dbx.Params{"t": title})
		if err != nil {
			t.Fatalf("%q: not created: %v", title, err)
		}
		if got := rec.GetString("customer"); got != want {
			t.Errorf("%q filed under customer %s, want %s", title, got, want)
		}
	}
}
