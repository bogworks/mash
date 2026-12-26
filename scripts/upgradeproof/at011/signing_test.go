package main

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestAdminSteps(t *testing.T) {
	b, err := os.ReadFile("../../../docs/compatibility.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "## Upgrading from 0.6.5 to 0.6.6") {
		t.Skip("the page has no section for 0.6.6")
	}
	sect := sectOf(string(b), "0.6.5", "0.6.6")
	admin, machine := splitAdmin(sect)
	if p := adminProblem(admin, "0.6.6"); p != "" {
		t.Fatal(p)
	}
	if p := orderProblem(orderFrom(machine)); p != "" {
		t.Fatal(p)
	}
	if c, err := signCommand(sect, "0.6.6"); err != nil || c != "go run github.com/bogworks/mash/scripts/signrecords@v0.6.6" {
		t.Fatal(c, err)
	}
	extra := append(append([]string{}, admin...), "Reboot the server.")
	if adminProblem(extra, "0.6.6") == "" || adminProblem(admin[1:], "0.6.6") == "" {
		t.Fatal("an unknown or a missing administrator step must be refused")
	}
}

func TestSplitAdmin(t *testing.T) {
	// Without a step that signs, a second list is not an administrator's list: every step stays a machine step.
	admin, machine := splitAdmin("1. Reboot.\n2. Wait.\n\n1. Check.\n")
	if admin != nil || !reflect.DeepEqual(machine, []string{"Reboot.", "Wait.", "Check."}) {
		t.Fatalf("%q %q", admin, machine)
	}
}

func TestEndsSigned(t *testing.T) {
	const want = "Signed 3 now, 0 signed before."
	note := "Notes, roles, hosts, labels, descriptions and capabilities were kept as they\n  stood. Nothing confirms them: look at them with mashctl endpoint show.\n"
	good := "signed acme.demo.alice\n" + want + "\n" + note
	if !endsSigned(good, want) {
		t.Fatal("the real ending")
	}
	for _, bad := range []string{good + "acme.demo.bob: not signed\n", "Signed 2 now, 0 signed before.\n" + note, "x " + want + "\n" + note, want + "\nnot all\n"} {
		if endsSigned(bad, want) {
			t.Fatalf("accepted %q", bad)
		}
	}
}
