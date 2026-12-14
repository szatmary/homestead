package main

import (
	"os"
	"os/exec"
	"testing"
)

// Run as root, as the helper is, dropping what it inherited leaves the
// process in no supplementary group, as well as all TestDropInherited
// checks. It needs sudo without a password, as the test machines have.
func TestDropInheritedAsRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("TestDropInherited checks the groups when the tests run as root")
	}
	if err := exec.Command("sudo", "-n", "true").Run(); err != nil {
		t.Skip("the test needs sudo without a password:", err)
	}
	r := decode(t, runChild(t, "drop", "sudo", "-n"))
	checkDropped(t, r)
	if len(r.Groups) != 0 {
		t.Errorf("the child is in the groups %v, want none", r.Groups)
	}
}
