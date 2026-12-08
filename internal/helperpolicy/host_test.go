package helperpolicy

import (
	"os/user"
	"testing"
)

func TestParseShapeErrors(t *testing.T) {
	for _, raw := range []string{
		`{"caller":[]}`,
		`{"caller":{"uid":1,"user":"a","extra":1}}`,
		`{"caller":{"user":"a"}}`,
		`{"caller":{"uid":1}}`,
		`{"caller":{"uid":1,"user":1}}`,
		`{"caller":{"uid":"x","user":"a"}}`,
		`{"caller":{"uid":1.5,"user":"a"}}`,
		`{"caller":{"uid":true,"user":"a"}}`,
		`{"tracked":[]}`,
		`{"tracked":{"enabled":true,"nope":1}}`,
		`{"tracked":{}}`,
		`{"tracked":{"enabled":"yes"}}`,
		`{"tracked":{"enabled":true,"managers":"pacman"}}`,
		`{"tracked":{"enabled":true,"packages":{}}}`,
		`{"system":[]}`,
		`{"system":{"enabled":"x","extra":true}}`,
		`{"windows":{}}`,
		`{"windows":[1]}`,
		`{"restart":[]}`,
		`{"restart":{"mode":1,"extra":true}}`,
		`{"restart":{"mode":"none","services":"nginx.service"}}`,
		`[]`,
		`"nope"`,
		`{"schemaVersion":1}`,
	} {
		if _, issues := Parse([]byte(raw)); len(issues) == 0 {
			t.Fatalf("accepted %s", raw)
		}
	}
}

func TestHostForLookups(t *testing.T) {
	h := HostFor("linux")
	if h.MinCallerUID != 1000 || h.OS != "linux" {
		t.Fatalf("%+v", h)
	}
	d := HostFor("darwin")
	if d.MinCallerUID != 501 {
		t.Fatal(d.MinCallerUID)
	}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	uid, err := h.LookupUser(u.Username)
	if err != nil {
		// Windows accounts use SIDs, not numeric uids. The helper does not
		// run there; this still executes the lookup error path.
		if _, err2 := h.LookupUser("no-such-genv-user-zz"); err2 == nil {
			t.Fatal("missing user accepted")
		}
		if _, err2 := h.LoadLocation("UTC"); err2 != nil {
			t.Fatal(err2)
		}
		return
	}
	name, err := h.LookupUID(uid)
	if err != nil || name == "" {
		t.Fatalf("lookup uid %d: %q %v", uid, name, err)
	}
	if _, err := h.LookupUser("no-such-genv-user-zz"); err == nil {
		t.Fatal("missing user accepted")
	}
	var missing bool
	for _, id := range []uint32{4294967294, 4294967293, 3999999999} {
		if _, err := h.LookupUID(id); err != nil {
			missing = true
			break
		}
	}
	if !missing {
		t.Fatal("every probed uid exists")
	}
	if _, err := h.LoadLocation("UTC"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.LoadLocation("Not/AZone"); err == nil {
		t.Fatal("bad zone accepted")
	}
}
