package quadlet

import (
	"strings"
	"testing"
)

func TestCheckGroup(t *testing.T) {
	def, err := Check("app1", []byte("[Homestead]\nGroup=apps\n[Container]\nImage=r.io/x\n"))
	if err != nil || def.Placement.Group != "apps" || def.NetworkOf != "" {
		t.Fatalf("Check = %+v, %v; want the group apps", def, err)
	}
	def, err = Check("app1", []byte("[Homestead]\nGroup=apps\n[Container]\nImage=r.io/x\nNetwork=vpn1.container\n"))
	if err != nil || def.NetworkOf != "vpn1" {
		t.Fatalf("Check = %+v, %v; want the network of vpn1", def, err)
	}

	const group = "[Homestead]\nGroup=apps\n"
	for _, c := range []struct {
		file string
		line int
		want string
	}{
		{"[Homestead]\nGroup=Bad_Name\n[Container]\nImage=r.io/x\n", 2, "Group=Bad_Name"},
		{"[Homestead]\nGroup=apps\nGroup=apps\n[Container]\nImage=r.io/x\n", 3, "Group= is set twice"},
		{"[Homestead]\nCopies=2\nGroup=apps\n[Container]\nImage=r.io/x\n", 2, "Group= needs Copies=1"},
		{"[Homestead]\nCopies=all\nGroup=apps\n[Container]\nImage=r.io/x\n", 2, "Group= needs Copies=1"},
		{"[Container]\nImage=r.io/x\nNetwork=vpn1.container\n", 3, "needs Group="},
		{group + "[Container]\nImage=r.io/x\nNetwork=app1.container\n", 0, "names this container itself"},
		{group + "[Container]\nImage=r.io/x\nNetwork=Bad_Name.container\n", 5, "Bad_Name"},
		{group + "[Container]\nImage=r.io/x\nNetwork=vpn1.container\nNetwork=vpn1.container\n", 6, "set twice"},
		{group + "[Container]\nImage=r.io/x\nNetwork=vpn1.container\nPublishPort=80:80\n", 6, "PublishPort= goes on vpn1"},
		{group + "[Container]\nImage=r.io/x\nNetwork=host\n", 5, "in a group"},
		{group + "[Container]\nImage=r.io/x\nNetwork=vpn1.container\nAddHost=a:192.0.2.1\n", 6, "AddHost= goes on vpn1"},
		{group + "[Container]\nImage=r.io/x\nNetwork=vpn1.container\nDNS=192.0.2.1\n", 6, "DNS= goes on vpn1"},
		{group + "[Container]\nImage=r.io/x\nNetwork=vpn1.container\nDNSOption=ndots:1\n", 6, "DNSOption= goes on vpn1"},
		{group + "[Container]\nImage=r.io/x\nDNSSearch=example.test\nNetwork=vpn1.container\n", 5, "DNSSearch= goes on vpn1"},
		{group + "[Container]\nImage=r.io/x\nNetwork=vpn1.container\nIP=192.0.2.2\n", 6, "IP= goes on vpn1"},
		{group + "[Container]\nImage=r.io/x\nNetwork=vpn1.container\nIP6=2001:db8::2\n", 6, "IP6= goes on vpn1"},
		{group + "[Container]\nImage=r.io/x\nNetwork=vpn1.container\nNetworkAlias=other\n", 6, "NetworkAlias= goes on vpn1"},
		{group + "[Container]\nImage=r.io/x\nNetwork=vpn1.container\nSysctl=kernel.shmmax=1 net.core.somaxconn=1\n", 6, "Sysctl= goes on vpn1"},
	} {
		_, err := Check("app1", []byte(c.file))
		problems, ok := err.(Problems)
		if !ok || len(problems) != 1 || problems[0].Line != c.line || !strings.Contains(problems[0].Message, c.want) {
			t.Errorf("Check(%q) = %v; want one problem at line %d holding %q", c.file, err, c.line, c.want)
		}
	}
}

// Podman takes these beside another container's network, and all of them
// in a group on its own network.
func TestCheckGroupNetworkKeys(t *testing.T) {
	for _, file := range []string{
		"Network=vpn1.container\nHostName=h\nExposeHostPort=80\nSysctl=kernel.shmmax=1\n",
		"DNS=192.0.2.1\nSysctl=net.core.somaxconn=1\n",
	} {
		if _, err := Check("app1", []byte("[Homestead]\nGroup=apps\n[Container]\nImage=r.io/x\n"+file)); err != nil {
			t.Errorf("Check(%q) = %v; want it accepted", file, err)
		}
	}
}

func TestAllowVPN(t *testing.T) {
	const image = "[Container]\nImage=r.io/x\n"
	const allowed = image + "AddCapability=NET_ADMIN\nAddDevice=/dev/net/tun\nNetwork=vpn1.container\n"
	wantAllowed(t, "a tunnel", []byte(allowed), dataDir)
	if out, leftOut := leftFile(t, image+"AddCapability=NET_ADMIN\nAddDevice=/dev/net/tun\n"); len(leftOut) != 0 || out != image+"AddCapability=NET_ADMIN\nAddDevice=/dev/net/tun\n" {
		t.Errorf("LeaveOut = %q, %v; want the file as it is", out, leftOut)
	}
	for _, line := range []string{
		"AddCapability=SYS_ADMIN", "AddCapability=NET_ADMIN SYS_ADMIN", "AddCapability=",
		"AddDevice=/dev/sda", "AddDevice=/dev/net/tun:/dev/sda", "Network=Bad_Name.container",
	} {
		if err := Allow([]byte(image+line+"\n"), dataDir); err == nil {
			t.Errorf("Allow accepts %s", line)
		}
	}
	for _, line := range []string{"AddCapability=NET_ADMIN", "AddDevice=/dev/net/tun"} {
		err := Allow([]byte(image+line+"\nNetwork=host\n"), dataDir)
		if err == nil || !strings.Contains(err.Error(), "not with Network=host") {
			t.Errorf("Allow(%s with Network=host) = %v; want it refused", line, err)
		}
	}
}

func TestFieldsGroup(t *testing.T) {
	const off = "[Container]\nImage=r.io/x\n"
	f, _, err := FieldsFromFile([]byte(off))
	if err != nil || f.Group != "" {
		t.Fatalf("FieldsFromFile = %+v, %v; want no group", f, err)
	}
	f.Group = "apps"
	on, err := FileFromFields(f, []byte(off))
	if want := off + "\n[Homestead]\nGroup=apps\n"; err != nil || string(on) != want {
		t.Fatalf("group set = %q, %v; want %q", on, err, want)
	}
	f, settings, err := FieldsFromFile(on)
	if err != nil || f.Group != "apps" || len(settings) != 0 {
		t.Fatalf("FieldsFromFile = %+v, %v, %v; want the group, and no setting", f, settings, err)
	}
	f.Group = "other"
	if got, err := FileFromFields(f, on); err != nil || string(got) != off+"\n[Homestead]\nGroup=other\n" {
		t.Errorf("group changed = %q, %v", got, err)
	}
	f.Group = ""
	if got, err := FileFromFields(f, on); err != nil || string(got) != off {
		t.Errorf("group cleared = %q, %v; want %q", got, err, off)
	}
	// Keep logs and the group go together, and leave nothing behind.
	f.Group, f.KeepLogs = "apps", true
	both, err := FileFromFields(f, []byte(off))
	if err != nil {
		t.Fatal(err)
	}
	f.Group, f.KeepLogs = "", false
	if got, err := FileFromFields(f, both); err != nil || string(got) != off {
		t.Errorf("both cleared = %q, %v; want %q", got, err, off)
	}
	fresh, err := FileFromFields(Fields{Image: "r.io/x", Copies: 1, Group: "apps"}, nil)
	if want := "[Homestead]\nCopies=1\nGroup=apps\n\n[Container]\nImage=r.io/x\n"; err != nil || string(fresh) != want {
		t.Errorf("new file = %q, %v; want %q", fresh, err, want)
	}
	for _, bad := range []Fields{{Image: "r.io/x", Copies: 2, Group: "apps"}, {Image: "r.io/x", Copies: 1, Group: "Bad_Name"}} {
		if _, err := FileFromFields(bad, nil); err == nil {
			t.Errorf("FileFromFields(%+v) made a file", bad)
		}
	}
}
