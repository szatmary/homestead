package quadlet

import (
	"reflect"
	"strings"
	"testing"
)

func TestWebTargets(t *testing.T) {
	at := func(port uint16, path string) WebTarget { return WebTarget{"127.0.0.1", port, path} }
	for name, c := range map[string]struct {
		file string
		want []WebTarget
	}{
		"each TCP port published, once": {
			"[Container]\nImage=r.io/x\nPublishPort=8080:80\nPublishPort=53:53/udp\nPublishPort=0.0.0.0:9000:1\nPublishPort=[::]:9001:1\nPublishPort=8080:81\n",
			[]WebTarget{at(8080, "/"), at(9000, "/"), at(9001, "/")},
		},
		"one address is dialed; loopback alone has no page": {
			"[Container]\nImage=r.io/x\nPublishPort=127.0.0.1:7000:1\nPublishPort=[::1]:7001:1\nPublishPort=192.0.2.5:7002:1\n",
			[]WebTarget{{"192.0.2.5", 7002, "/"}},
		},
		"Web= lines are all there is": {
			"[Homestead]\nWeb=8080/admin\nWeb=9100\n[Container]\nImage=r.io/x\nPublishPort=8080:80\nPublishPort=8081:81\n",
			[]WebTarget{at(8080, "/admin"), at(9100, "/")},
		},
		"the host network with no Web= has none": {
			"[Container]\nImage=r.io/x\nNetwork=host\n", nil,
		},
		"another's network with no Web= has none": {
			"[Homestead]\nGroup=g\n[Container]\nImage=r.io/x\nNetwork=y.container\n", nil,
		},
		"another's network has its Web= lines": {
			"[Homestead]\nGroup=g\nWeb=8080\n[Container]\nImage=r.io/x\nNetwork=y.container\n",
			[]WebTarget{at(8080, "/")},
		},
	} {
		def, err := Check("x", []byte(c.file))
		if err != nil || !reflect.DeepEqual(def.Web, c.want) {
			t.Errorf("%s: Web = %v, %v; want %v", name, def.Web, err, c.want)
		}
	}
}

func TestWebRefusals(t *testing.T) {
	for _, value := range []string{"", "0", "70000", "http", "80admin", "80/a b", "80/a#b", "80/%zz"} {
		problemAt(t, container("[Homestead]\nWeb="+value+"\n"), 2, "is not <port>[/path]")
	}
	problemAt(t, container("[Homestead]\nWeb=80\nWeb=80/\n"), 3, "named twice")
}

// Web= lines are Homestead's: the unit's file is the same without them, and
// they are settings of the file alone, with no field.
func TestWebLinesStayInTheFile(t *testing.T) {
	plain := "[Homestead]\nCopies=1\n\n[Container]\nImage=r.io/x\n"
	with := strings.Replace(plain, "Copies=1\n", "Copies=1\nWeb=80/admin\n", 1)
	if got, want := Quadlet([]byte(with)), Quadlet([]byte(plain)); string(got) != string(want) {
		t.Errorf("Quadlet = %q, want %q", got, want)
	}
	_, settings, err := FieldsFromFile([]byte(with))
	if want := []Setting{{3, "Homestead", "Web", "80/admin"}}; err != nil || !reflect.DeepEqual(settings, want) {
		t.Errorf("FieldsFromFile settings = %v, %v; want %v", settings, err, want)
	}
}

// A range may publish every port: only the first few are looked at.
func TestWebTargetsAreFew(t *testing.T) {
	file := "[Container]\nImage=r.io/x\nPublishPort=127.0.0.1:1-100:1-100\nPublishPort=1000-60000:1000-60000\n"
	def, err := Check("x", []byte(file))
	if err != nil || len(def.Web) != 16 || def.Web[0].Port != 1000 || def.Web[15].Port != 1015 {
		t.Errorf("Web = %v, %v; want ports 1000 to 1015", def.Web, err)
	}
	def, err = Check("x", []byte("[Homestead]\nWeb=50000\n"+file))
	if want := []WebTarget{{"127.0.0.1", 50000, "/"}}; err != nil || !reflect.DeepEqual(def.Web, want) {
		t.Errorf("Web = %v, %v; want %v", def.Web, err, want)
	}
}
