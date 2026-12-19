package subjects

import (
	"strings"
	"testing"

	kitsubjects "github.com/stone-age-io/kit/subjects"
)

func TestParseTicketEvent(t *testing.T) {
	s := Default()
	cases := []struct {
		subject string
		org     string
		verb    string
		ok      bool
	}{
		{"helpdesk.org123.cmd.tickets.create", "org123", "create", true},
		{"helpdesk.org123.cmd.tickets.comment", "org123", "comment", true},
		{"helpdesk.cmd.tickets.create", "", "", false},              // relative, but no home org set
		{"helpdesk.org123.cmd.tickets", "", "", false},              // missing verb
		{"helpdesk.org123.tickets.create", "", "", false},           // the shape before ADR 0008
		{"kiosk.org123.cmd.tickets.create", "", "", false},          // wrong app
		{"helpdesk.org123.evt.tickets.create", "", "", false},       // wrong channel
		{"helpdesk.org123.cmd.tickets.create.extra", "", "", false}, // too many tokens
	}
	for _, c := range cases {
		org, verb, ok := s.ParseTicketEvent(c.subject)
		if org != c.org || verb != c.verb || ok != c.ok {
			t.Errorf("ParseTicketEvent(%q) = (%q,%q,%v), want (%q,%q,%v)",
				c.subject, org, verb, ok, c.org, c.verb, c.ok)
		}
	}
}

// A relative subject is the helpdesk's own organization (ADR 0011 rule 3);
// a scoped one is still the imported org, home set or not.
func TestParseTicketEventWithHomeOrg(t *testing.T) {
	s := Default().WithOrg("operator")
	cases := []struct {
		subject, org, verb string
		ok                 bool
	}{
		{"helpdesk.cmd.tickets.create", "operator", "create", true},
		{"helpdesk.acme.cmd.tickets.create", "acme", "create", true},
		{"helpdesk.cmd.tickets", "", "", false},
		{"helpdesk.cmd.tickets.create.extra", "", "", false},
		{"helpdesk.evt.tickets.create", "", "", false},
	}
	for _, c := range cases {
		org, verb, ok := s.ParseTicketEvent(c.subject)
		if org != c.org || verb != c.verb || ok != c.ok {
			t.Errorf("ParseTicketEvent(%q) = (%q,%q,%v), want (%q,%q,%v)",
				c.subject, org, verb, ok, c.org, c.verb, c.ok)
		}
	}
}

func TestCustomerSidePublishSubject(t *testing.T) {
	if got := Default().TicketCreate(); got != "helpdesk.cmd.tickets.create" {
		t.Errorf("TicketCreate() = %q", got)
	}
}

func TestStreamWildcardsCoverHubSubjects(t *testing.T) {
	got := Default().StreamWildcards()
	if len(got) != 2 || got[0] != "helpdesk.cmd.tickets.>" || got[1] != "helpdesk.*.cmd.tickets.>" {
		t.Errorf("StreamWildcards() = %v", got)
	}
	// One consumer takes both, and JetStream refuses overlapping filters.
	if err := kitsubjects.Disjoint(got...); err != nil {
		t.Errorf("the two ingest filters overlap: %v", err)
	}
}

func TestEventSubject(t *testing.T) {
	s := Default()
	cases := []struct {
		customerID string
		eventType  string
		want       string
	}{
		{"rec8f3x", "ticket.created", "helpdesk.rec8f3x.evt.ticket.created"},
		{"rec8f3x", "ticket.status_changed", "helpdesk.rec8f3x.evt.ticket.status_changed"},
		{"custABC", "visit.scheduled", "helpdesk.custABC.evt.visit.scheduled"},
	}
	for _, c := range cases {
		if got := s.EventSubject(c.customerID, c.eventType); got != c.want {
			t.Errorf("EventSubject(%q,%q) = %q, want %q", c.customerID, c.eventType, got, c.want)
		}
	}
}

func TestEventStreamWildcards(t *testing.T) {
	got := Default().EventStreamWildcards()
	if len(got) != 1 || got[0] != "helpdesk.*.evt.>" {
		t.Errorf("EventStreamWildcards() = %v", got)
	}
}

// TestStreamsDisjoint is the tripwire against reintroducing a JetStream subject
// overlap between the ingest and notification streams. Overlap is a property of
// the filters, not of the concrete subjects we intend to publish: NATS rejects
// a second stream whose subject set shares ANY concrete subject with an
// existing one. The ingest filter is helpdesk.*.cmd.tickets.> (token 2 is a
// wildcard that swallows anything), so the streams can only be proven disjoint
// at token 3. This asserts that discriminator differs, and that a real
// outbound subject is not matched by the ingest parser (so it can never loop).
func TestStreamsDisjoint(t *testing.T) {
	s := Default().WithOrg("operator")
	scoped := s.StreamWildcards()[1]      // helpdesk.*.cmd.tickets.>
	events := s.EventStreamWildcards()[0] // helpdesk.*.evt.>

	ingestTok := strings.Split(scoped, ".")
	eventsTok := strings.Split(events, ".")
	if ingestTok[0] != eventsTok[0] {
		t.Fatalf("streams should share the app root token: %q vs %q", ingestTok[0], eventsTok[0])
	}
	if ingestTok[2] == eventsTok[2] {
		t.Fatalf("token 3 must discriminate the streams; both are %q — overlap", ingestTok[2])
	}

	// A concrete outbound subject must not parse as a ticket event (belt-and-
	// suspenders loop guard: even if it reached the ingest consumer, it would
	// be ignored rather than projected as a ticket). Home set, so the relative
	// branch is live too.
	if _, _, ok := s.ParseTicketEvent(s.EventSubject("rec123", "ticket.created")); ok {
		t.Error("an outbound event subject was parsed as a ticket event — loop risk")
	}
}

// The same guarantee through the kit's overlap check, which reasons about the
// wildcards themselves rather than one token: it is the check every app runs
// over its stream filters (ADR 0008).
func TestStreamFiltersDisjoint(t *testing.T) {
	s := Default()
	filters := append(s.StreamWildcards(), s.EventStreamWildcards()...)
	if err := kitsubjects.Disjoint(filters...); err != nil {
		t.Fatal(err)
	}
}
