package v1

import "time"

// Additive to contract v48 (card D6, docs/dns-contract.md section 13):
// what each nameserver of a domain answers right now for one record set,
// asked live by the controller (outbound DNS only), so the console never
// shows an answer it did not see.

// SchemaDNSAnswerCheck is GET /api/v1/dns/domains/{id}/answers?name=&type=.
const SchemaDNSAnswerCheck = "eridian.dns_answer_check/v1"

func init() { Schemas = append(Schemas, SchemaDNSAnswerCheck) }

// DNSAnswerState is what one nameserver answered compared with the saved
// record set.
type DNSAnswerState string

const (
	AnswerMatch DNSAnswerState = "match" // exactly the saved values
	// AnswerDifferent: other values than the saved ones (an old copy, a
	// change not applied yet, or values the set no longer has).
	AnswerDifferent DNSAnswerState = "different"
	// AnswerMissing: no values (NXDOMAIN or NODATA) while values are saved.
	AnswerMissing DNSAnswerState = "missing"
	// AnswerAbsent: no values and none saved (the set does not exist).
	AnswerAbsent DNSAnswerState = "absent"
	// AnswerAnswered: values that cannot be compared with the saved ones
	// (an ALIAS is answered with the target's addresses).
	AnswerAnswered DNSAnswerState = "answered"
	// AnswerNotAuthoritative: the server answered without the AA bit (it
	// does not hold the domain).
	AnswerNotAuthoritative DNSAnswerState = "not_authoritative"
	// AnswerRefused: an error answer (REFUSED, SERVFAIL, ...).
	AnswerRefused DNSAnswerState = "refused"
	// AnswerUnreachable: no answer (timeout, connection refused, no address).
	AnswerUnreachable DNSAnswerState = "unreachable"
)

// DNSServerAnswer is one nameserver address's answer.
type DNSServerAnswer struct {
	// Name is the nameserver's host name (public name of an Eridian
	// server, or an NS name the parent zone lists).
	Name     string `json:"name"`
	NodeID   string `json:"node_id,omitempty"`
	NodeName string `json:"node_name,omitempty"`
	// Address is the IP address asked ("" when none is known).
	Address string         `json:"address,omitempty"`
	State   DNSAnswerState `json:"state"`
	// Values are the answer's values in canonical form (TXT values are
	// data from the network).
	Values []string `json:"values,omitempty"`
	Error  string   `json:"error,omitempty"`
	// Millis is how long the answer took.
	Millis int `json:"millis,omitempty"`
}

// DNSAnswerCheck (eridian.dns_answer_check/v1) is what the domain's
// nameservers answer for one name and type now: for a hosted domain its
// assigned Eridian nameservers, for a provider domain the nameservers the
// parent zone lists. Expected are the saved values (none: the set does not
// exist). Message says why no server could be asked.
type DNSAnswerCheck struct {
	Schema    string            `json:"schema"`
	DomainID  string            `json:"domain_id"`
	Domain    string            `json:"domain"`
	Name      string            `json:"name"`
	Type      RecordType        `json:"type"`
	CheckedAt time.Time         `json:"checked_at"`
	Expected  []string          `json:"expected,omitempty"`
	Servers   []DNSServerAnswer `json:"servers"`
	Message   string            `json:"message,omitempty"`
}
