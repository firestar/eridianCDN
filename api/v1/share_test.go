package v1

import (
	"strings"
	"testing"
	"time"
)

func sampleShare() *Share {
	return &Share{Schema: SchemaShare, ID: fixedID(PrefixShare, 4), Name: "web_assets", Description: "static site",
		Paused: true, PauseReason: "migration", Revision: 3, Policy: SharePolicy{
			Schedule:   ShareSchedule{Mode: ScheduleWindows, Windows: []ScheduleWindow{{Days: []string{"mon", "fri"}, Start: "22:00", End: "06:00"}}},
			Bandwidth:  ShareBandwidth{PerTransfer: 10 << 20, PerNode: 80 << 20},
			Retention:  ShareRetention{Days: 14, Versions: 10},
			Exclusions: []string{"*.tmp", "/build/", "logs/**/*.gz"},
		}}
}

func sampleShareMember() *ShareMember {
	at := t0.Add(time.Minute)
	return &ShareMember{Schema: SchemaShareMember, ShareID: fixedID(PrefixShare, 4), NodeID: fixedID(PrefixNode, 1),
		Role: ShareReceiveOnly, Path: `D:\Sync\web_assets`, OS: "windows", Revision: 2,
		Status: &ShareMemberStatus{State: MemberRejected, Message: "folder overlaps share share_x", ReportedAt: &at, ReportedRevision: 2}}
}

func TestShareGolden(t *testing.T) {
	for _, c := range []struct {
		file, schema string
		doc          any
		fresh        func() any
	}{
		{"share.json", SchemaShare, sampleShare(), func() any { return &Share{} }},
		{"share_member.json", SchemaShareMember, sampleShareMember(), func() any { return &ShareMember{} }},
	} {
		t.Run(c.file, func(t *testing.T) { checkGolden(t, c.file, c.schema, c.doc, c.fresh) })
	}
}

func TestCleanLocalPath(t *testing.T) {
	ok := []struct{ os, in, want string }{
		{"linux", "/srv/web", "/srv/web"},
		{"linux", "/data/a b/ü", "/data/a b/ü"},
		{"windows", `D:\Sync\web`, `D:\Sync\web`},
		{"windows", "d:/Sync/web", `D:\Sync\web`},
		{"windows", `C:\Users\svc\Windows Files`, `C:\Users\svc\Windows Files`},
	}
	for _, c := range ok {
		got, err := CleanLocalPath(c.os, c.in)
		if err != nil || got != c.want {
			t.Errorf("%s %q: got %q, %v; want %q", c.os, c.in, got, err, c.want)
		}
	}
	bad := []struct{ os, in string }{
		{"linux", ""}, {"linux", "srv/web"}, {"linux", "/"}, {"linux", "/srv/web/"}, {"linux", "/srv//web"},
		{"linux", "/srv/./web"}, {"linux", "/srv/../etc"}, {"linux", "/proc/1"}, {"linux", "/dev"}, {"linux", "/srv/a\x00b"},
		{"linux", "/run"}, {"windows", `\\server\share\x`}, {"windows", `\\?\C:\x`}, {"windows", `D:\`}, {"windows", `D:`},
		{"windows", `Sync\web`}, {"windows", `D:\Sync\`}, {"windows", `D:\Sync\..\x`}, {"windows", `D:\Sync\a:b`},
		{"windows", `D:\Sync\nul`}, {"windows", `D:\Sync\COM1.txt`}, {"windows", `D:\Sync\x.`}, {"windows", `C:\Windows\Temp`},
		{"windows", `c:\WINDOWS`}, {"darwin", "/srv/web"}, {"linux", "/" + strings.Repeat("a", MaxLocalPathLen)},
	}
	for _, c := range bad {
		if got, err := CleanLocalPath(c.os, c.in); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("%s %q accepted as %q", c.os, c.in, got)
		}
	}
}

func TestLocalPathsOverlap(t *testing.T) {
	for _, c := range []struct {
		os, a, b string
		want     bool
	}{
		{"linux", "/srv/web", "/srv/web", true},
		{"linux", "/srv/web", "/srv/web/img", true},
		{"linux", "/srv/web/img", "/srv/web", true},
		{"linux", "/srv/web", "/srv/website", false},
		{"linux", "/srv/Web", "/srv/web", false},
		{"windows", `D:\Sync\Web`, `d:\sync\web\x`, true},
		{"windows", `D:\Sync\web`, `D:\Sync\webx`, false},
		{"windows", `D:\Sync\web`, `E:\Sync\web`, false},
	} {
		if got := LocalPathsOverlap(c.os, c.a, c.b); got != c.want {
			t.Errorf("%s %q %q: %v, want %v", c.os, c.a, c.b, got, c.want)
		}
	}
}

func TestExclusions(t *testing.T) {
	set, err := CompileExclusions([]string{"*.tmp", "/build", "cache/", "logs/**/*.gz", "**/secret", "docs/draft?.md"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		rel  string
		dir  bool
		want bool
	}{
		{"a.tmp", false, true},
		{"deep/er/a.tmp", false, true},
		{"a.tmpx", false, false},
		{"build", true, true},
		{"build/out.js", false, true}, // below an excluded directory
		{"src/build", true, false},    // anchored
		{"cache", true, true},
		{"x/cache", true, true},
		{"cache", false, false}, // dir-only
		{"logs/a.gz", false, true},
		{"logs/2026/12/a.gz", false, true},
		{"logs/a.txt", false, false},
		{"other/logs/a.gz", false, false},
		{"secret", false, true},
		{"a/b/secret", true, true},
		{"docs/draft1.md", false, true},
		{"docs/draft10.md", false, false},
		{"readme.md", false, false},
	} {
		if got := set.Excluded(c.rel, c.dir); got != c.want {
			t.Errorf("Excluded(%q, dir=%v) = %v, want %v", c.rel, c.dir, got, c.want)
		}
	}
	if set.Match("build/out.js", false) {
		t.Error("Match must only test the path itself")
	}
	var empty *ExclusionSet
	if empty.Excluded("a.tmp", false) || !empty.Empty() {
		t.Error("nil set excludes")
	}
	for _, p := range []string{"", "/", "a\\b", "a/../b", "a//b", "***", "a**b", "[", strings.Repeat("x", 300), "a\x01"} {
		if _, err := CompileExclusions([]string{p}); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("pattern %q accepted", p)
		}
	}
}

func TestScheduleAllows(t *testing.T) {
	night := ShareSchedule{Mode: ScheduleWindows, Windows: []ScheduleWindow{{Days: []string{"mon"}, Start: "22:00", End: "06:00"}}}
	mon := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC) // a Monday
	for _, c := range []struct {
		at   time.Time
		want bool
	}{
		{mon.Add(21*time.Hour + 59*time.Minute), false},
		{mon.Add(22 * time.Hour), true},
		{mon.Add(29 * time.Hour), true},                               // Tue 05:00 belongs to Monday's window
		{mon.Add(30 * time.Hour), false},                              // Tue 06:00 end is exclusive
		{mon.Add(-2 * time.Hour), false},                              // Sun 22:00
		{mon.Add(5 * time.Hour), false},                               // Mon 05:00 belongs to Sunday's window
		{mon.Add(22 * time.Hour).In(time.FixedZone("x", 3600)), true}, // zone ignored
	} {
		if got := night.Allows(c.at); got != c.want {
			t.Errorf("%v: %v, want %v", c.at, got, c.want)
		}
	}
	day := ShareSchedule{Mode: ScheduleWindows, Windows: []ScheduleWindow{{Start: "09:00", End: "24:00"}}}
	if !day.Allows(mon.Add(23*time.Hour+59*time.Minute)) || day.Allows(mon.Add(8*time.Hour)) {
		t.Error("daily window")
	}
	if !(ShareSchedule{Mode: ScheduleContinuous}).Allows(mon) || (ShareSchedule{Mode: ScheduleManual}).Allows(mon) {
		t.Error("continuous/manual")
	}
}

func TestShareValidation(t *testing.T) {
	if err := sampleShare().Validate(); err != nil {
		t.Fatal(err)
	}
	if err := sampleShareMember().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(s *Share){
		"name":            func(s *Share) { s.Name = "9lives" },
		"name chars":      func(s *Share) { s.Name = "a b" },
		"mode":            func(s *Share) { s.Policy.Schedule.Mode = "sometimes" },
		"no windows":      func(s *Share) { s.Policy.Schedule.Windows = nil },
		"windows extra":   func(s *Share) { s.Policy.Schedule.Mode = ScheduleContinuous },
		"bad start":       func(s *Share) { s.Policy.Schedule.Windows[0].Start = "24:00" },
		"bad end":         func(s *Share) { s.Policy.Schedule.Windows[0].End = "6:00" },
		"empty window":    func(s *Share) { s.Policy.Schedule.Windows[0].End = "22:00" },
		"day":             func(s *Share) { s.Policy.Schedule.Windows[0].Days = []string{"monday"} },
		"dup day":         func(s *Share) { s.Policy.Schedule.Windows[0].Days = []string{"mon", "mon"} },
		"tiny bandwidth":  func(s *Share) { s.Policy.Bandwidth.PerTransfer = 1000 },
		"huge bandwidth":  func(s *Share) { s.Policy.Bandwidth.PerNode = MaxBandwidth + 1 },
		"transfer > node": func(s *Share) { s.Policy.Bandwidth.PerTransfer = 100 << 20 },
		"retention days":  func(s *Share) { s.Policy.Retention.Days = -1 },
		"versions":        func(s *Share) { s.Policy.Retention.Versions = MaxRetentionVersions + 1 },
		"exclusion":       func(s *Share) { s.Policy.Exclusions = []string{"../x"} },
		"dup exclusion":   func(s *Share) { s.Policy.Exclusions = []string{"*.tmp", "*.tmp"} },
		"reason":          func(s *Share) { s.PauseReason = "a\nb" },
	} {
		s := sampleShare()
		mut(s)
		if err := s.Validate(); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("share %s: %v", name, err)
		}
	}
	for name, mut := range map[string]func(m *ShareMember){
		"role":          func(m *ShareMember) { m.Role = "mirror" },
		"path os":       func(m *ShareMember) { m.OS = "linux" },
		"not canonical": func(m *ShareMember) { m.Path = "D:/Sync/web_assets" },
		"state":         func(m *ShareMember) { m.Status.State = "great" },
		"node":          func(m *ShareMember) { m.NodeID = fixedID(PrefixSite, 1) },
	} {
		m := sampleShareMember()
		mut(m)
		if err := m.Validate(); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("member %s: %v", name, err)
		}
	}
	node := fixedID(PrefixNode, 1)
	a := ShareAssignment{Schema: SchemaShareAssignment, Assign: []ShareAssignmentItem{{NodeID: node, Role: ShareReadWrite, Path: "/srv/x"}}}
	if err := a.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, a := range map[string]ShareAssignment{
		"empty":     {Schema: SchemaShareAssignment},
		"dup":       {Schema: SchemaShareAssignment, Assign: a.Assign, Remove: []string{node}},
		"role":      {Schema: SchemaShareAssignment, Assign: []ShareAssignmentItem{{NodeID: node, Role: "x", Path: "/srv/x"}}},
		"no path":   {Schema: SchemaShareAssignment, Assign: []ShareAssignmentItem{{NodeID: node, Role: ShareReadWrite}}},
		"bad node":  {Schema: SchemaShareAssignment, Remove: []string{"node_x"}},
		"too large": {Schema: SchemaShareAssignment, Remove: make([]string, MaxShareBatch+1)},
	} {
		if err := a.Validate(); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("assignment %s: %v", name, err)
		}
	}
	// Snapshot shares are checked against the node's platform; reports in
	// heartbeats must use known states.
	snap := sampleSnapshot()
	snap.Shares = []NodeShare{{ShareID: fixedID(PrefixShare, 4), Name: "web", Role: ShareReadWrite, Path: `D:\x`,
		Policy: DefaultSharePolicy(), ShareRevision: 1, MemberRevision: 1}}
	if err := snap.Validate(); CodeOf(err) != CodeInvalidArgument || !strings.HasPrefix(err.(*Error).Field, "shares[0]") {
		t.Errorf("windows path on linux node: %v", err)
	}
	snap.Shares[0].Path = "/srv/web"
	if err := snap.Validate(); err != nil {
		t.Errorf("valid snapshot share: %v", err)
	}
	hb := sampleHeartbeat()
	hb.Shares = []ShareReport{{ShareID: fixedID(PrefixShare, 4), MemberRevision: 1, State: MemberPending}}
	if err := hb.Validate(); CodeOf(err) != CodeInvalidArgument {
		t.Errorf("pending is not reportable: %v", err)
	}
	hb.Shares[0].State = MemberRejected
	if err := hb.Validate(); err != nil {
		t.Errorf("valid report: %v", err)
	}
}
