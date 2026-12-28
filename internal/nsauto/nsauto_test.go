package nsauto

import (
	"maps"
	"testing"

	apiv1 "eridian/api/v1"
)

func TestAssign(t *testing.T) {
	const dom = "example.com"
	c := func(id, manual string) Candidate { return Candidate{NodeID: id, NodeName: "srv-" + id, Manual: manual} }
	off := func(id, manual string) Candidate {
		return Candidate{NodeID: id, NodeName: "srv-" + id, Manual: manual, Off: true}
	}
	for name, tc := range map[string]struct {
		domain  string
		cands   []Candidate
		current map[string]int
		want    map[string]int
	}{
		"off assigns nothing":           {"", []Candidate{c("a", ""), c("b", "ns1.example.com")}, nil, map[string]int{}},
		"off keeps numbers":             {"", []Candidate{c("a", "")}, map[string]int{"a": 3, "gone": 1}, map[string]int{"a": 3}},
		"from one, by name":             {dom, []Candidate{c("b", ""), c("a", "")}, nil, map[string]int{"a": 1, "b": 2}},
		"stable":                        {dom, []Candidate{c("a", ""), c("b", "")}, map[string]int{"a": 2, "b": 1}, map[string]int{"a": 2, "b": 1}},
		"lowest free":                   {dom, []Candidate{c("a", ""), c("b", ""), c("n", "")}, map[string]int{"a": 1, "b": 3}, map[string]int{"a": 1, "b": 3, "n": 2}},
		"freed number is reused":        {dom, []Candidate{c("b", ""), c("n", "")}, map[string]int{"gone": 1, "b": 2}, map[string]int{"b": 2, "n": 1}},
		"never renumbered to fill gaps": {dom, []Candidate{c("b", "")}, map[string]int{"gone": 1, "b": 2}, map[string]int{"b": 2}},
		"matching manual names keep their numbers": {dom, []Candidate{c("a", "ns4.example.com"), c("b", "ns2.example.com"), c("c", ""), c("d", "")}, nil,
			map[string]int{"a": 4, "b": 2, "c": 1, "d": 3}},
		"seen later while free": {dom, []Candidate{c("a", "ns7.example.com"), c("b", "")}, map[string]int{"a": 1, "b": 2}, map[string]int{"a": 7, "b": 2}},
		"typed number wins":     {dom, []Candidate{c("a", "ns2.example.com"), c("b", "")}, map[string]int{"b": 2}, map[string]int{"a": 2, "b": 1}},
		"other manual name":     {dom, []Candidate{c("a", "dns.example.net"), c("b", "")}, nil, map[string]int{"b": 1}},
		"override keeps number": {dom, []Candidate{c("a", "dns.example.net"), c("b", "")}, map[string]int{"a": 1}, map[string]int{"a": 1, "b": 2}},
		"not a number name":     {dom, []Candidate{c("a", "ns01.example.com"), c("b", "ns0.example.com"), c("c", "ns1.sub.example.com"), c("d", "")}, nil, map[string]int{"d": 1}},
		"same name typed twice": {dom, []Candidate{c("a", "ns1.example.com"), c("b", "ns1.example.com"), c("c", "")}, nil, map[string]int{"a": 1, "c": 2}},
		"typed over someone's":  {dom, []Candidate{c("a", "ns1.example.com"), c("b", "")}, map[string]int{"b": 1}, map[string]int{"a": 1, "b": 2}},
		"only the one in the way moves": {dom, []Candidate{c("a", ""), c("b", ""), c("t", "ns1.example.com")}, map[string]int{"a": 1, "b": 2},
			map[string]int{"a": 3, "b": 2, "t": 1}},
		"typed over an overridden number":           {dom, []Candidate{c("a", "dns.example.net"), c("t", "ns1.example.com")}, map[string]int{"a": 1}, map[string]int{"t": 1}},
		"typed swap":                                {dom, []Candidate{c("a", "ns1.example.com"), c("b", "ns2.example.com")}, map[string]int{"a": 2, "b": 1}, map[string]int{"a": 1, "b": 2}},
		"typed twice: the holder keeps it":          {dom, []Candidate{c("a", "ns1.example.com"), c("b", "ns1.example.com")}, map[string]int{"b": 1}, map[string]int{"b": 1}},
		"a server that is off keeps its typed name": {dom, []Candidate{c("a", ""), off("b", "ns1.example.com")}, map[string]int{"b": 1}, map[string]int{"a": 2}},
		"typed twice: the one that is on":           {dom, []Candidate{off("a", "ns1.example.com"), c("b", "ns1.example.com")}, nil, map[string]int{"b": 1}},
		"swap needs a free slot":                    {dom, []Candidate{c("a", "ns1.example.com"), c("b", "ns2.example.com")}, map[string]int{"a": 2}, map[string]int{"a": 1, "b": 2}},
	} {
		if got := Assign(tc.domain, tc.cands, tc.current); !maps.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

func TestEffective(t *testing.T) {
	on := Names{Domain: &apiv1.DNSDomain{Name: "example.com"}, Numbers: map[string]int{"a": 2}}
	off := Names{Numbers: map[string]int{"a": 2}}
	for name, tc := range map[string]struct {
		n       Names
		id      string
		manual  string
		enabled bool
		want    string
		src     apiv1.NameserverNameSource
	}{
		"auto":             {on, "a", "", true, "ns2.example.com", apiv1.NameSourceAuto},
		"manual wins":      {on, "a", "dns.example.net", true, "dns.example.net", apiv1.NameSourceManual},
		"switched off":     {on, "a", "", false, "", ""},
		"no number yet":    {on, "b", "", true, "", ""},
		"feature off":      {off, "a", "", true, "", ""},
		"off, manual":      {off, "a", "dns.example.net", false, "dns.example.net", apiv1.NameSourceManual},
		"zero value is ok": {Names{}, "a", "", true, "", ""},
	} {
		if got, src := tc.n.Effective(tc.id, tc.manual, tc.enabled); got != tc.want || src != tc.src {
			t.Errorf("%s: %q %q", name, got, src)
		}
	}
}
