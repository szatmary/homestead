package quadlet

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/szatmary/homestead/examples"
)

func TestNameFromFileName(t *testing.T) {
	ok := map[string]string{
		"hello.container":                      "hello",
		"x.container":                          "x",
		strings.Repeat("a", 63) + ".container": strings.Repeat("a", 63),
	}
	for in, want := range ok {
		got, err := NameFromFileName(in)
		if err != nil || got != want {
			t.Errorf("NameFromFileName(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{
		"Hello.container", "-x.container", "x-.container", "a_b.container",
		"new.container", strings.Repeat("a", 64) + ".container",
		"hello.pod", "hello", ".container",
	}
	for _, in := range bad {
		if got, err := NameFromFileName(in); err == nil {
			t.Errorf("NameFromFileName(%q) = %q, nil; want an error", in, got)
		}
	}
}

func TestCheckHelloExample(t *testing.T) {
	def, err := Check("hello", examples.Hello())
	if p := def.Placement; err != nil || !p.All || p.Failover != FailoverMove {
		t.Fatalf("Check = %+v, %v; want a placement on all nodes, nil", def.Placement, err)
	}
	if want := "docker.io/library/busybox:1.37"; def.Image != want {
		t.Errorf("Check gives the image %q, want %q", def.Image, want)
	}
}

func TestHelloPublishesItsPort(t *testing.T) {
	def, err := Check("hello", examples.Hello())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if want := []HostPort{{8088, "tcp"}}; !slices.Equal(def.Ports, want) {
		t.Errorf("the hello world takes the ports %v, want %v", def.Ports, want)
	}
	if strings.Contains(string(examples.Hello()), "Network=") {
		t.Error("the hello world has a Network= line; it should publish its port instead")
	}
}

func TestCheckRefusesName(t *testing.T) {
	if _, err := Check("New", []byte(valid)); err == nil {
		t.Fatal("Check accepted an invalid name")
	}
	var ps Problems
	if _, err := Check("new", []byte(valid)); errors.As(err, &ps) {
		t.Fatalf("a name error should not be Problems: %v", err)
	}
}

// No container may be called registry, the name of the registry's Cluster
// folder; the records of that folder, which go by the name too, still pass
// CheckName.
func TestRegistryIsAReservedContainerName(t *testing.T) {
	if err := CheckWorkloadName(RegistryName); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Errorf("CheckWorkloadName(%q) = %v, want it reserved", RegistryName, err)
	}
	if err := CheckName(RegistryName); err != nil {
		t.Errorf("CheckName(%q) = %v, want nil: the registry's own records go by it", RegistryName, err)
	}
	if got, err := NameFromFileName(RegistryName + ".container"); err == nil {
		t.Errorf("NameFromFileName(%q) = %q, nil; want an error", RegistryName+".container", got)
	}
	var ps Problems
	if _, err := Check(RegistryName, []byte(valid)); err == nil || errors.As(err, &ps) {
		t.Errorf("Check(%q) = %v, want the name refused, not Problems", RegistryName, err)
	}
	for _, name := range []string{"registry2", "my-registry", "new"} {
		if err := CheckWorkloadName(name); (err == nil) != (name != "new") {
			t.Errorf("CheckWorkloadName(%q) = %v", name, err)
		}
	}
}

// No container may take the name of one of the cluster's system Cluster
// folders, the registry's or the KV's; the records of the KV's folder,
// which go by its name, still pass CheckName.
func TestSystemFolderNamesAreReserved(t *testing.T) {
	for _, name := range []string{"kv", "registry"} {
		if err := CheckWorkloadName(name); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Errorf("CheckWorkloadName(%q) = %v, want it reserved", name, err)
		}
	}
	if err := CheckName("kv"); err != nil {
		t.Errorf("CheckName(%q) = %v, want nil: the KV's own records go by it", "kv", err)
	}
}

const valid = "[Homestead]\nCopies=all\n[Container]\nImage=r.io/x\n"

func TestCheckRefusals(t *testing.T) {
	tests := []struct {
		name string
		file []byte
		line int
		msg  string
	}{
		{"other key", []byte("[Homestead]\nCopies=all\nFoo=1"), 3, "Foo"},
		{"no container", []byte("[Homestead]\nCopies=all\n"), 0, "Image="},
		{"no image", []byte("[Homestead]\nCopies=all\n[Container]\nExec=a\n"), 0, "Image="},
		{"empty image", []byte("[Homestead]\nCopies=all\n[Container]\nImage=\n"), 4, "Image="},
		{"too big", []byte(valid + strings.Repeat("#", MaxFileBytes)), 0, "64 KiB"},
		{"bad utf8", []byte(valid + "# \xff\n"), 0, "UTF-8"},
		{"outside section", []byte("Image=r.io/x\n" + valid), 1, "section"},
		{"not an assignment", []byte(valid + "nonsense\n"), 5, "="},
		{"unclosed header", []byte(valid + "[Unit\n"), 5, "]"},
	}
	for _, tc := range tests {
		_, err := Check("x", tc.file)
		var ps Problems
		if !errors.As(err, &ps) {
			t.Errorf("%s: err = %v; want Problems", tc.name, err)
			continue
		}
		found := false
		for _, p := range ps {
			if p.Line == tc.line && strings.Contains(p.Message, tc.msg) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: no problem at line %d containing %q in %v", tc.name, tc.line, tc.msg, ps)
		}
	}
}

func TestProblemsError(t *testing.T) {
	ps := Problems{{Line: 7, Message: "a"}, {Line: 9, Message: "b"}, {Message: "c"}}
	if got, want := ps.Error(), "line 7: a; line 9: b; c"; got != want {
		t.Errorf("Error() = %q; want %q", got, want)
	}
}

func TestCRLFAndBOMAccepted(t *testing.T) {
	file := "\xEF\xBB\xBF" + strings.ReplaceAll(valid, "\n", "\r\n")
	if def, err := Check("x", []byte(file)); err != nil || !def.Placement.All {
		t.Fatalf("Check = %+v, %v", def, err)
	}
	got := Quadlet([]byte(file))
	if want := "[Container]\r\nImage=r.io/x\r\n"; string(got) != want {
		t.Errorf("Quadlet = %q; want the BOM dropped and CRLF kept: %q", got, want)
	}
}

// A file that starts with a BOM and with the [Container] section loses the
// BOM too: what Quadlet returns is never the start of a file.
func TestQuadletDropsTheBOMBeforeAnySection(t *testing.T) {
	file := "\xEF\xBB\xBF[Container]\nImage=r.io/x\n[Homestead]\nCopies=all\n"
	if got, want := string(Quadlet([]byte(file))), "[Container]\nImage=r.io/x\n"; got != want {
		t.Errorf("Quadlet = %q; want %q", got, want)
	}
}

func TestWithDefault(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"after the section's first header", "[Service]\nRestart=always\n[Service]\n", "[Service]\nT=9\nRestart=always\n[Service]\n"},
		{"set already", "[Service]\nT=1\n", "[Service]\nT=1\n"},
		{"set empty", "[Service]\nT=\n", "[Service]\nT=\n"},
		{"set in another section", "[Container]\nT=1\n", "[Container]\nT=1\n\n[Service]\nT=9\n"},
		{"no section", "[Container]\nImage=r.io/x\n", "[Container]\nImage=r.io/x\n\n[Service]\nT=9\n"},
		{"no final line ending", "[Container]\r\nImage=r.io/x", "[Container]\r\nImage=r.io/x\r\n\r\n[Service]\r\nT=9\r\n"},
		{"a header with no line ending", "[Container]\nImage=r.io/x\n[Service]", "[Container]\nImage=r.io/x\n[Service]\nT=9\n"},
		// A continued value that looks like a header is a value, and a
		// continued T= is set.
		{"a header inside a continuation", "[Container]\nExec=a \\\n[Service]\n", "[Container]\nExec=a \\\n[Service]\n\n[Service]\nT=9\n"},
		{"a key inside a continuation", "[Service]\nT=1 \\\n2\n", "[Service]\nT=1 \\\n2\n"},
	} {
		if got := string(WithDefault([]byte(tc.in), "Service", "T", "9")); got != tc.want {
			t.Errorf("%s: WithDefault = %q; want %q", tc.name, got, tc.want)
		}
	}
}

func TestQuadletStripsOnlyHomestead(t *testing.T) {
	for _, eol := range []string{"\n", "\r\n"} {
		in := strings.ReplaceAll("# top\n[Unit]\nDescription=d\n\n[Homestead]\n# c\nCopies=all\n\n[Container]\nImage=r.io/x\nExec=a \\\n[b]\n", "\n", eol)
		want := strings.ReplaceAll("# top\n[Unit]\nDescription=d\n\n[Container]\nImage=r.io/x\nExec=a \\\n[b]\n", "\n", eol)
		if got := Quadlet([]byte(in)); string(got) != want {
			t.Errorf("eol %q: Quadlet = %q; want %q", eol, got, want)
		}
	}
	// Without a trailing newline, the last line is kept as it is.
	in := "[Container]\nImage=r.io/x\n[Homestead]\nCopies=all"
	if got := Quadlet([]byte(in)); string(got) != "[Container]\nImage=r.io/x\n" {
		t.Errorf("Quadlet = %q", got)
	}
}

const nodeA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
const nodeB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"

func container(homestead string) []byte {
	return []byte(homestead + "[Container]\nImage=r.io/x\n")
}

// problemAt fails the test unless Check refuses file with a problem on line
// that contains msg.
func problemAt(t *testing.T, file []byte, line int, msg string) {
	t.Helper()
	_, err := Check("x", file)
	ps, ok := errors.AsType[Problems](err)
	if !ok {
		t.Errorf("Check(%q) = %v; want Problems", file, err)
		return
	}
	for _, p := range ps {
		if p.Line == line && strings.Contains(p.Message, msg) {
			return
		}
	}
	t.Errorf("Check(%q): no problem at line %d containing %q in %v", file, line, msg, ps)
}

func TestCopies(t *testing.T) {
	for in, want := range map[string]Placement{
		"[Homestead]\nCopies=1\n":                {Copies: 1},
		"[Homestead]\nCopies=3\n":                {Copies: 3},
		"[Homestead]\nCopies=all\n":              {All: true},
		"[Homestead]\n":                          {Copies: 1},
		"":                                       {Copies: 1},
		"[Homestead]\nCopies=2\nFailover=stay\n": {Copies: 2, Failover: FailoverStay},
		"[Homestead]\nCopies=4294967295\n":       {Copies: 4294967295},
	} {
		def, err := Check("x", container(in))
		if got := def.Placement; err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("Check(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	problemAt(t, container("[Homestead]\nCopies=0\n"), 2, "Copies=0")
	problemAt(t, container("[Homestead]\nCopies=-1\n"), 2, "Copies=-1")
	problemAt(t, container("[Homestead]\nCopies=two\n"), 2, "Copies=two")
	problemAt(t, container("[Homestead]\nCopies=4294967296\n"), 2, "Copies=4294967296 is too many copies: use a whole number from 1 to 4294967295, or all")
	problemAt(t, container("[Homestead]\nCopies=18446744073709551616\n"), 2, "Copies=18446744073709551616 is too many copies")
	problemAt(t, container("[Homestead]\nCopies=1\nCopies=2\n"), 3, "Copies= is set twice")
	problemAt(t, container("[Homestead]\nCopies=all\nCopies=all\n"), 3, "Copies= is set twice")
}

func TestNodes(t *testing.T) {
	def, err := Check("x", container("[Homestead]\nNodes="+nodeA+" "+nodeB+"\nNodes="+nodeB+"\nNodes="+nodeA+"\n"))
	got := def.Placement
	want := []uuid.UUID{uuid.MustParse(nodeA), uuid.MustParse(nodeB)}
	if err != nil || !slices.Equal(got.Nodes, want) {
		t.Errorf("Check = %+v, %v; want nodes %v, once each, in file order", got, err, want)
	}
	problemAt(t, container("[Homestead]\nNodes="+nodeA+" mac-mini\n"), 2, `"mac-mini"`)
	problemAt(t, container("[Homestead]\nNodes="+strings.ToUpper(nodeA)+"\n"), 2, "not a node ID")
}

func TestFailover(t *testing.T) {
	for in, want := range map[string]Failover{"stay": FailoverStay, "move": FailoverMove} {
		def, err := Check("x", container("[Homestead]\nFailover="+in+"\n"))
		if got := def.Placement; err != nil || got.Failover != want {
			t.Errorf("Failover=%s: Check = %+v, %v; want %v", in, got, err, want)
		}
	}
	// Nothing moves with Copies=all, so any Failover= is refused (spec §5.1).
	problemAt(t, container("[Homestead]\nCopies=all\nFailover=stay\n"), 3, "Failover= has no meaning with Copies=all")
	problemAt(t, container("[Homestead]\nFailover=move\nCopies=all\n"), 2, "Failover= has no meaning with Copies=all")
	problemAt(t, container("[Homestead]\nFailover=stay\nFailover=move\n"), 3, "Failover= is set twice")
	problemAt(t, container("[Homestead]\nFailover=wander\n"), 2, "Failover=wander")
}

func TestPlacementKeyGone(t *testing.T) {
	problemAt(t, container("[Homestead]\nPlacement=every-node\n"), 2, "Copies=")
}

func TestImageFullyQualified(t *testing.T) {
	for _, image := range []string{
		"docker.io/library/busybox:1.37",
		"ghcr.io/a/b@sha256:" + strings.Repeat("a", 64),
		"localhost:5000/x",
		"localhost/x",
		"registry.local/x",
	} {
		if _, err := Check("x", []byte("[Container]\nImage="+image+"\n")); err != nil {
			t.Errorf("Image=%s: %v", image, err)
		}
	}
	for _, image := range []string{"busybox:1.37", "library/busybox", "busybox"} {
		problemAt(t, []byte("[Homestead]\n[Container]\nImage="+image+"\n"), 3, "docker.io/library/busybox:1.37")
	}
}

func TestHostPorts(t *testing.T) {
	for in, want := range map[string][]HostPort{
		"8080:80":             {{8080, "tcp"}},
		"53:53/udp":           {{53, "udp"}},
		"5000:5000/sctp":      {{5000, "sctp"}},
		"127.0.0.1:9000:9000": {{9000, "tcp"}},
		"[::1]:8080:80":       {{8080, "tcp"}},
		"8000-8002:8000-8002": {{8000, "tcp"}, {8001, "tcp"}, {8002, "tcp"}},
		"80":                  nil,
		"127.0.0.1::80":       nil,
		"[::1]:80":            nil,
	} {
		def, err := Check("x", []byte("[Container]\nImage=r.io/x\nPublishPort="+in+"\n"))
		if err != nil || !reflect.DeepEqual(def.Ports, want) {
			t.Errorf("PublishPort=%s: Check = %v, %v; want ports %v", in, def.Ports, err, want)
		}
	}
	file := "[Container]\nImage=r.io/x\nPublishPort=80:80\nPublishPort=80:81\nPublishPort=80:80/udp\n[Service]\nPublishPort=junk\n"
	def, err := Check("x", []byte(file))
	if want := []HostPort{{80, "tcp"}, {80, "udp"}}; err != nil || !reflect.DeepEqual(def.Ports, want) {
		t.Errorf("Check = %v, %v; want ports %v, once each and from [Container] only", def.Ports, err, want)
	}
}

// Every port of a range counts, once, in the order the file first publishes
// it: a range of every port among them.
func TestHostPortsOfEveryPort(t *testing.T) {
	file := "[Container]\nImage=r.io/x\nPublishPort=1-65535:1-65535\nPublishPort=80:80\nPublishPort=1-2:1-2/udp\n"
	def, err := Check("x", []byte(file))
	if err != nil {
		t.Fatal(err)
	}
	var want []HostPort
	for p := 1; p <= 65535; p++ {
		want = append(want, HostPort{uint16(p), "tcp"})
	}
	want = append(want, HostPort{1, "udp"}, HostPort{2, "udp"})
	if !slices.Equal(def.Ports, want) {
		t.Errorf("Check gives %d ports, want %d: every TCP port once, in order, then UDP 1 and 2", len(def.Ports), len(want))
	}
}

func TestPublishPortRefusals(t *testing.T) {
	for _, in := range []string{"abc:80", "8080:abc", "8080:80/icmp", "0:80", "9000-8000:80", "::1:8080:80", "65536:80", "", "1:2:3:4"} {
		problemAt(t, []byte("[Container]\nImage=r.io/x\nPublishPort="+in+"\n"), 3, "PublishPort=")
	}
}

func TestWithKey(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"replaces a key", "[Service]\nT=1\nU=2\n", "[Service]\nU=2\nT=9\n"},
		{"replaces every copy", "[Service]\nT=1\nT=2\n[Container]\nImage=r.io/x\n", "[Service]\nT=9\n[Container]\nImage=r.io/x\n"},
		{"adds at the section's end", "[Service]\nU=2\n\n[Container]\nImage=r.io/x\n", "[Service]\nU=2\nT=9\n\n[Container]\nImage=r.io/x\n"},
		{"leaves another section's key", "[Container]\nT=1\n", "[Container]\nT=1\n\n[Service]\nT=9\n"},
		{"adds the section", "[Container]\nImage=r.io/x\n", "[Container]\nImage=r.io/x\n\n[Service]\nT=9\n"},
		{"keeps a BOM", "\xEF\xBB\xBF[Service]\nT=1\n", "\xEF\xBB\xBF[Service]\nT=9\n"},
		{"keeps CRLF", "[Service]\r\nT=1\r\n[Container]\r\n", "[Service]\r\nT=9\r\n[Container]\r\n"},
		{"no final line ending", "[Service]\r\nT=1", "[Service]\r\nT=9\r\n"},
		{"a continued value", "[Service]\nT=1 \\\n2\nU=3\n", "[Service]\nU=3\nT=9\n"},
	} {
		if got := string(WithKey([]byte(tc.in), "Service", "T", "9")); got != tc.want {
			t.Errorf("%s: WithKey = %q; want %q", tc.name, got, tc.want)
		}
	}
}

func TestWithLine(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"keeps the key's other lines", "[Container]\nVolume=/a:/a\nImage=r.io/x\n", "[Container]\nVolume=/a:/a\nImage=r.io/x\nVolume=/m:/data\n"},
		{"adds the section", "[Unit]\nDescription=x\n", "[Unit]\nDescription=x\n\n[Container]\nVolume=/m:/data\n"},
		{"keeps CRLF", "[Container]\r\nVolume=/a:/a\r\n[Service]\r\n", "[Container]\r\nVolume=/a:/a\r\nVolume=/m:/data\r\n[Service]\r\n"},
		{"no final line ending", "[Container]\r\nImage=r.io/x", "[Container]\r\nImage=r.io/x\r\nVolume=/m:/data\r\n"},
	} {
		if got := string(WithLine([]byte(tc.in), "Container", "Volume", "/m:/data")); got != tc.want {
			t.Errorf("%s: WithLine = %q; want %q", tc.name, got, tc.want)
		}
	}
}

func TestHasLine(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     bool
	}{
		{"has it", "# a comment\n[Unit]\nBindsTo=b.service\n[Container]\nImage=r.io/x\n", true},
		{"has it with CRLF", "[Unit]\r\nBindsTo=b.service\r\n", true},
		{"has it continued", "[Unit]\nBindsTo=\\\nb.service\n", true},
		{"a longer value", "[Unit]\nBindsTo=b.service \\\nc.service\n", false},
		{"in another section", "[Service]\nBindsTo=b.service\n", false},
		{"another value", "[Unit]\nBindsTo=c.service\n", false},
		{"commented out", "[Unit]\n#BindsTo=b.service\n", false},
	} {
		got, err := HasLine([]byte(tc.in), "Unit", "BindsTo", "b.service")
		if err != nil || got != tc.want {
			t.Errorf("%s: HasLine = %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
	if _, err := HasLine([]byte("Image=r.io/x\n"), "Unit", "BindsTo", "b.service"); err == nil {
		t.Error("HasLine of a file that is no unit file gave no error")
	}
}

func TestCheckLocal(t *testing.T) {
	// A path names a mount point, the path in hex, and a folder, the path
	// escaped as systemd escapes one into a unit name ('-' as \x2d): each name
	// may be 255 bytes at most.
	hexLimit, escapeLimit := "/"+strings.Repeat("a", 126), "/"+strings.Repeat("-", 63)
	ok := map[string][]string{
		"[Homestead]\nLocalFolder=" + hexLimit + "\n":                         {hexLimit},
		"[Homestead]\nLocalFolder=" + escapeLimit + "\n":                      {escapeLimit},
		"[Homestead]\nCopies=all\nLocalFolder=/data\n":                        {"/data"},
		"[Homestead]\nCopies=2\nLocalFolder=/data\nLocalFolder=/data/db\n":    {"/data", "/data/db"},
		"[Homestead]\nLocalFolder=/data\n[Container]\nVolume=/srv/x:/other\n": {"/data"},
		"[Homestead]\n": nil,
	}
	for in, want := range ok {
		file := in
		if !strings.Contains(in, "[Container]") {
			file += "[Container]\n"
		}
		def, err := Check("x", []byte(file+"Image=r.io/x\n"))
		if err != nil || !reflect.DeepEqual(def.Local, want) {
			t.Errorf("Check(%q) = %+v, %v; want Local %q", in, def.Local, err, want)
		}
	}
	type refusal struct {
		in   string
		line int
		msg  string
	}
	for _, tc := range []refusal{
		{"[Homestead]\nLocalFolder=data\n", 2, "LocalFolder=data is not an absolute path"},
		{"[Homestead]\nLocalFolder=/data/\n", 2, "LocalFolder=/data/ is not a clean path: write LocalFolder=/data"},
		{"[Homestead]\nLocalFolder=/data/../x\n", 2, "LocalFolder=/data/../x is not a clean path: write LocalFolder=/x"},
		{"[Homestead]\nLocalFolder=/\n", 2, "LocalFolder=/: the path can't be /"},
		{"[Homestead]\nLocalFolder=/data:x\n", 2, "LocalFolder=/data:x has a colon in its path, which Volume= would split"},
		{"[Homestead]\nLocalFolder=/data:ro\n", 2, "LocalFolder=/data:ro: only a Network folder can be read-only"},
		{"[Homestead]\nLocalFolder=/my data\n", 2, "LocalFolder=/my data has white space, a quote or a backslash in its path, which Volume= would split"},
		{"[Homestead]\nLocalFolder=/data\t2\n", 2, "LocalFolder=/data\t2 has white space, a quote or a backslash in its path, which Volume= would split"},
		{"[Homestead]\nClusterFolder=/it's\n", 2, "ClusterFolder=/it's has white space, a quote or a backslash in its path, which Volume= would split"},
		{"[Homestead]\nLocalFolder=/data\\x\n", 2, "LocalFolder=/data\\x has white space, a quote or a backslash in its path, which Volume= would split"},
		{"[Homestead]\nLocalFolder=/data/%h\n", 2, "LocalFolder=/data/%h has a % or $ in its path, which systemd would expand"},
		{"[Homestead]\nLocalFolder=/data/${HOME}\n", 2, "LocalFolder=/data/${HOME} has a % or $ in its path, which systemd would expand"},
		{"[Homestead]\nLocalFolder=" + hexLimit + "a\n", 2, "LocalFolder=" + hexLimit + "a has too long a path"},
		{"[Homestead]\nLocalFolder=" + escapeLimit + "-\n", 2, "LocalFolder=" + escapeLimit + "- has too long a path"},
		{"[Homestead]\nLocalFolder=/data\nLocalFolder=/data\n", 3, "/data is a folder twice"},
		{"[Homestead]\nLocalFolder=/data\n[Container]\nVolume=/srv/x:/data\n", 2, "/data is a folder, and also mounted by line 4"},
		{"[Homestead]\nLocalFolder=/data\n[Container]\nVolume=/data\n", 2, "/data is a folder, and also mounted by line 4"},
		{"[Homestead]\nLocalFolder=/data\n[Container]\nMount=type=tmpfs,dst=/data\n", 2, "/data is a folder, and also mounted by line 4"},
		{"[Homestead]\nLocalFolder=/data\n[Container]\nMount=type=bind,source=/srv/x,target=/data\n", 2, "/data is a folder, and also mounted by line 4"},
		{"[Homestead]\nLocalFolder=/data\n[Container]\nMount=type=tmpfs,destination=/data\n", 2, "/data is a folder, and also mounted by line 4"},
		{"[Homestead]\nLocalFolder=/data\n[Container]\nTmpfs=/data:size=1m\n", 2, "/data is a folder, and also mounted by line 4"},
	} {
		file := tc.in
		if !strings.Contains(file, "[Container]") {
			file += "[Container]\n"
		}
		problemAt(t, []byte(file+"Image=r.io/x\n"), tc.line, tc.msg)
	}
}

// NetworkFolder= names a whole share at a path in the container, which no other
// folder has, mounted read-only after :ro, its one option. A folder in a
// share is no share: a person adds a share for it.
func TestCheckNetwork(t *testing.T) {
	const share = "2b8f4d6a-9c1e-4a3b-8d5f-7e9a1c3b5d70"
	ok := map[string][]NetworkFolder{
		"NetworkFolder=" + share + ":/media":                          {{Share: share, Path: "/media"}},
		"NetworkFolder=" + share + ":/media:ro":                       {{Share: share, Path: "/media", ReadOnly: true}},
		"LocalFolder=/config\nNetworkFolder=" + share + ":/config/tv": {{Share: share, Path: "/config/tv"}},
	}
	for in, want := range ok {
		def, err := Check("x", container("[Homestead]\n"+in+"\n"))
		if err != nil || !reflect.DeepEqual(def.Network, want) {
			t.Errorf("Check(%q) = %+v, %v; want NetworkFolder %+v", in, def.Network, err, want)
		}
	}
	for in, msg := range map[string]string{
		"NetworkFolder=/media":                                   "NetworkFolder=/media: write <network folder ID>:<path>",
		"NetworkFolder=media:/media":                             `NetworkFolder=media:/media: "media" is not a network folder ID`,
		"NetworkFolder=" + strings.ToUpper(share) + ":/media":    "is not a network folder ID",
		"NetworkFolder=" + share + "/Movies:/movies":             `"` + share + `/Movies" is not a network folder ID`,
		"NetworkFolder=" + share + ":media":                      "NetworkFolder=" + share + ":media is not an absolute path",
		"NetworkFolder=" + share + ":/media/":                    "NetworkFolder=" + share + ":/media/ is not a clean path: write NetworkFolder=" + share + ":/media",
		"NetworkFolder=" + share + ":/media/:ro":                 "NetworkFolder=" + share + ":/media/:ro is not a clean path: write NetworkFolder=" + share + ":/media:ro",
		"NetworkFolder=" + share + ":/media:rw":                  "NetworkFolder=" + share + ":/media:rw: the only option is ro",
		"NetworkFolder=" + share + ":/media:":                    "NetworkFolder=" + share + ":/media:: the only option is ro",
		"NetworkFolder=" + share + ":/media:ro:ro":               "NetworkFolder=" + share + ":/media:ro:ro: the only option is ro",
		"NetworkFolder=" + share + ":/media :ro":                 "NetworkFolder=" + share + ":/media :ro has white space, a quote or a backslash in its path, which Volume= would split",
		"LocalFolder=/media\nNetworkFolder=" + share + ":/media": "/media is a folder twice",
	} {
		file := container("[Homestead]\n" + in + "\n")
		line := 2 + strings.Count(in, "\n")
		problemAt(t, file, line, msg)
	}
}

func TestUnknownHomesteadKeyListsAllKeys(t *testing.T) {
	problemAt(t, container("[Homestead]\nFoo=1\n"), 2, "its keys are Copies=, Nodes=, Failover=, KeepLogs=, Group=, Device=, LocalFolder=, NetworkFolder=, ClusterFolder= and Web=")
}

// twoNodes is a Nodes= line naming two nodes, as a Cluster folder needs.
const twoNodes = "Nodes=2f0e3b4c-5d6e-4f70-8a9b-0c1d2e3f4a5b 3a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d\n"

// ClusterFolder= is a folder the leader-eligible nodes keep copies of: a path in
// the container, which no other folder has, as LocalFolder='s is.
func TestCheckClusterFolders(t *testing.T) {
	def, err := Check("x", container("[Homestead]\n"+twoNodes+"LocalFolder=/cache\nClusterFolder=/config\nClusterFolder=/data\n"))
	if err != nil || !slices.Equal(def.Cluster, []string{"/config", "/data"}) || !slices.Equal(def.Local, []string{"/cache"}) {
		t.Errorf("Check = %+v, %v; want Cluster /config, /data and Local /cache", def, err)
	}
	problemAt(t, container("[Homestead]\n"+twoNodes+"ClusterFolder=data\n"), 3, "ClusterFolder=data is not an absolute path")
	problemAt(t, container("[Homestead]\n"+twoNodes+"ClusterFolder=/config:ro\n"), 3, "ClusterFolder=/config:ro: only a Network folder can be read-only")
	problemAt(t, container("[Homestead]\n"+twoNodes+"LocalFolder=/data\nClusterFolder=/data\n"), 4, "/data is a folder twice")
}

// A Cluster folder's container runs one copy, on any node of its list, one
// node or more, or any node: the leader-eligible nodes keep the folder's
// copies, and the container reaches them over the network.
func TestClusterNeedsOneCopy(t *testing.T) {
	problemAt(t, container("[Homestead]\nCopies=2\n"+twoNodes+"ClusterFolder=/data\n"), 2, "Cluster needs one copy")
	problemAt(t, container("[Homestead]\n"+twoNodes+"ClusterFolder=/data\nCopies=all\n"), 4, "Cluster needs one copy")
	for _, placement := range []string{"Copies=1\n" + twoNodes, "Nodes=2f0e3b4c-5d6e-4f70-8a9b-0c1d2e3f4a5b\n", ""} {
		if _, err := Check("x", container("[Homestead]\n"+placement+"ClusterFolder=/data\n")); err != nil {
			t.Errorf("Check of one copy, placed by %q = %v; want none", placement, err)
		}
	}
}

// Device= names a shared device. It repeats, each value a container name
// named once, and needs Copies=1: a device is on one node.
func TestDeviceKey(t *testing.T) {
	for _, in := range []string{"[Homestead]\nDevice=gpu\nDevice=sdr\n", "[Homestead]\nCopies=1\nDevice=gpu\nDevice=sdr\n"} {
		def, err := Check("x", container(in))
		if err != nil || !slices.Equal(def.Devices, []string{"gpu", "sdr"}) {
			t.Errorf("Check(%q) = %+v, %v; want the devices gpu, sdr", in, def.Devices, err)
		}
	}
	problemAt(t, container("[Homestead]\nDevice=gpu\nDevice=gpu\n"), 3, "Device=gpu is named twice")
	problemAt(t, container("[Homestead]\nCopies=2\nDevice=gpu\n"), 2, "Device= needs Copies=1")
	problemAt(t, container("[Homestead]\nDevice=gpu\nCopies=all\n"), 3, "Device= needs Copies=1")
	problemAt(t, container("[Homestead]\nDevice=Bad_Name\n"), 2, `Device=Bad_Name: container name "Bad_Name" may hold only lowercase letters, digits and -`)
}

// A secret file goes inside a Local or Cluster folder, inside what a line
// mounts, or anywhere else; not at a folder's path or one a line mounts, not
// above either or above another secret file, not inside a Network folder,
// and not at another secret file's path. Inside and above go by whole
// parts of a path: /data2 is not inside /data.
func TestCheckSecretFilePaths(t *testing.T) {
	const share = "2b8f4d6a-9c1e-4a3b-8d5f-7e9a1c3b5d70"
	// Eight lines: the first Secret= line is line 9.
	base := "[Homestead]\nLocalFolder=/data\nClusterFolder=/config\nNetworkFolder=" + share + ":/mnt/share\n[Container]\nImage=r.io/x\nVolume=app1-cache:/cache\nTmpfs=/run/app\n"
	for _, target := range []string{"/data/app/key", "/config/app.json", "/cache/k", "/run/app/k", "/etc/app/key", "/data2/k", "/mnt/shared/k"} {
		file := base + "Secret=app1/key,type=mount,target=" + target + "\n"
		def, err := Check("app1", []byte(file))
		want := []SecretUse{{Name: "app1/key", Type: SecretMount, Target: target, Mode: 0o400}}
		if err != nil || !reflect.DeepEqual(def.Secrets, want) {
			t.Errorf("Check of a secret file at %s = %+v, %v; want the file", target, def.Secrets, err)
		}
	}
	for _, tc := range []struct {
		lines []string
		line  int
		msg   string
	}{
		{[]string{"Secret=a,type=mount,target=/data"}, 9, "is a folder's path"},
		{[]string{"Secret=a,type=mount,target=/mnt/share"}, 9, "is a folder's path"},
		{[]string{"Secret=a,type=mount,target=/cache"}, 9, "is mounted by line 7"},
		{[]string{"Secret=a,type=mount,target=/run"}, 9, "above"},
		{[]string{"Secret=a,type=mount,target=/mnt"}, 9, "above"},
		{[]string{"Secret=a,type=mount,target=/mnt/share/k"}, 9, "inside a Network folder"},
		{[]string{"Secret=a,type=mount,target=/etc/app/key", "Secret=b,type=mount,target=/etc/app/key"}, 10, "twice"},
		{[]string{"Secret=a,type=mount,target=/etc/app", "Secret=b,type=mount,target=/etc/app/key"}, 9, "above"},
		{[]string{"Secret=b,type=mount,target=/etc/app/key", "Secret=a,type=mount,target=/etc/app"}, 10, "above"},
	} {
		file := []byte(base + strings.Join(tc.lines, "\n") + "\n")
		problemAt(t, file, tc.line, tc.msg)
		if _, err := Check("app1", file); err != nil {
			if problems, _ := errors.AsType[Problems](err); len(problems) != 1 {
				t.Errorf("Check(%q) = %v; want one problem", file, err)
			}
		}
	}
}

// WithImage changes the value of Image= in [Container] where it stands, and
// no other byte.
func TestWithImageKeepsTheRestOfTheFile(t *testing.T) {
	const image = "registry.homestead.internal/team/app:2"
	for name, c := range map[string]struct{ file, want string }{
		"plain": {
			"[Container]\nImage=registry.homestead.internal/team/app:1\nExec=a\n",
			"[Container]\nImage=" + image + "\nExec=a\n",
		},
		"spacing, CRLF, a BOM, comments, no last line ending": {
			"\ufeff[Unit]\r\nDescription=team/app:1\r\n[Container]\r\n# Image=team/app:1\r\n  Image =  team/app:1  \r\n[Service]\r\nRestart=always",
			"\ufeff[Unit]\r\nDescription=team/app:1\r\n[Container]\r\n# Image=team/app:1\r\n  Image =  " + image + "  \r\n[Service]\r\nRestart=always",
		},
		"value on a continued line": {
			"[Container]\nImage=\\\n team/app:1\n",
			"[Container]\nImage=\\\n " + image + "\n",
		},
	} {
		if got := string(WithImage([]byte(c.file), image)); got != c.want {
			t.Errorf("%s: WithImage = %q, want %q", name, got, c.want)
		}
	}
}
