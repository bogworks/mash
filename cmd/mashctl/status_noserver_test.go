package main

import "testing"

// #1097: with no server configured, status says so and exits 1; doctor's config row says the same.
func TestStatusNoServerConfigured(t *testing.T) {
	w := newConfWorld(t, false)
	r := w.run("status")
	if r.out != "" || r.errs != "error: mash is not set up here\nhint: mashctl init --config ~/mash-nats/mash-setup.yaml\n" || r.code != 1 {
		t.Errorf("status: %d %q %q", r.code, r.out, r.errs)
	}
	r = w.run("status", "--json")
	if r.out != "{\"error\":\"mash is not set up here\",\"hint\":\"mashctl init --config ~/mash-nats/mash-setup.yaml\"}\n" || r.errs != "" || r.code != 1 {
		t.Errorf("status --json: %d %q %q", r.code, r.out, r.errs)
	}
}

func TestDoctorNoServerConfigured(t *testing.T) {
	w := newConfWorld(t, false)
	r := w.run("doctor")
	want := "config     FAIL  mash is not set up here\nserver     skip  needs the config\nsign-in    skip  needs the server\n" +
		"storage    skip  needs sign-in\nendpoints  skip  needs the storage\nkeys       skip  needs sign-in\n\n1 problem.\n"
	if r.out != want || r.errs != "hint: mashctl init --config ~/mash-nats/mash-setup.yaml\n" || r.code != 1 {
		t.Errorf("doctor: %d %q %q", r.code, r.out, r.errs)
	}
}

// #1534: with a server and no admin credentials, status says the credentials are not set: no "not ok", no doctor hint.
func TestStatusNoAdminCreds(t *testing.T) {
	w := newConfWorld(t, false)
	w.a.env["MASH_SERVER"] = "tls://x:4222"
	w.a.env["MASH_ENDPOINT"] = "acme.demo.alice"
	r := w.run("status")
	want := "tls://x:4222: admin credentials are not set: set MASH_ADMIN_CREDS, or\n  \"admin_creds\" in config.json\n"
	if r.out != want || r.errs != "" || r.code != 1 {
		t.Errorf("status: %d %q %q", r.code, r.out, r.errs)
	}
}

// A server named by the environment alone, with no config and no owner, is a status of that server: the admin
// credentials row, as it always was.
func TestStatusNoAdminCredsServerOnly(t *testing.T) {
	w := newConfWorld(t, false)
	w.a.env["MASH_SERVER"] = "tls://x:4222"
	r := w.run("status")
	want := "tls://x:4222: admin credentials are not set: set MASH_ADMIN_CREDS, or\n  \"admin_creds\" in config.json\n"
	if r.out != want || r.errs != "" || r.code != 1 {
		t.Errorf("status: %d %q %q", r.code, r.out, r.errs)
	}
}
