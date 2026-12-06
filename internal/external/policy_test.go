package external

import (
	"testing"

	"github.com/ks1686/genv/internal/schema"
)

func TestExecutionPolicy(t *testing.T) {
	tests := []struct {
		name       string
		input      PolicyInput
		wantDenied bool
	}{
		{name: "verified asset interactive", input: PolicyInput{Verified: true}},
		{name: "verified asset unattended", input: PolicyInput{Verified: true, Mode: ExecutionUnattended}},
		{name: "unverified interactive", input: PolicyInput{}},
		{name: "unverified yes denied", input: PolicyInput{Mode: ExecutionAssumeYes}, wantDenied: true},
		{name: "unverified scheduler denied", input: PolicyInput{Mode: ExecutionUnattended}, wantDenied: true},
		{name: "insecure scheduler denied", input: PolicyInput{Verified: true, InsecureTransport: true, Mode: ExecutionUnattended}, wantDenied: true},
		{name: "script yes needs opt in", input: PolicyInput{Verified: true, Script: true, Mode: ExecutionAssumeYes}, wantDenied: true},
		{name: "script scheduler opted in", input: PolicyInput{Verified: true, Script: true, BackgroundAllowed: true, Mode: ExecutionUnattended}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckExecutionPolicy(tt.input)
			if (err != nil) != tt.wantDenied {
				t.Fatalf("CheckExecutionPolicy() error=%v, wantDenied=%v", err, tt.wantDenied)
			}
		})
	}
}

func verified(pkg schema.Package) schema.Package {
	pkg.External.Verify = []schema.ExternalVerification{{Type: "sha256", Value: "abc"}}
	return pkg
}

func TestBackgroundPolicy(t *testing.T) {
	host := Host{OS: "linux", Arch: "amd64"}
	base := func(install schema.ExternalInstall, allow bool) schema.Package {
		return schema.Package{ID: "tool", External: &schema.ExternalRecipe{
			AllowBackgroundExecution: allow,
			Platforms: []schema.ExternalPlatform{{
				OS: []string{"linux"}, Arch: []string{"amd64"}, Install: install,
			}},
		}}
	}
	got := BackgroundPolicy(base(schema.ExternalInstall{Type: "script", Scope: "user"}, false), host)
	if !got.Deferred || len(got.SystemDestinations) != 0 || got.Unknown {
		t.Fatalf("script without consent = %+v", got)
	}
	opted := BackgroundPolicy(verified(base(schema.ExternalInstall{Type: "script", Scope: "user"}, true)), host)
	if opted.Deferred || len(opted.SystemDestinations) != 0 || opted.Unknown || opted.RuntimeNote == "" {
		t.Fatalf("opted-in user script = %+v", opted)
	}
	direct := BackgroundPolicy(verified(base(schema.ExternalInstall{Type: "direct", Scope: "user", Destination: "~/bin/tool"}, false)), host)
	if direct.Deferred || len(direct.SystemDestinations) != 0 || direct.Unknown || direct.RuntimeNote == "" {
		t.Fatalf("user-scope direct = %+v", direct)
	}
	system := BackgroundPolicy(verified(base(schema.ExternalInstall{Type: "direct", Scope: "system", Destination: "/usr/local/bin/tool"}, false)), host)
	if len(system.SystemDestinations) != 1 || system.SystemDestinations[0] != "/usr/local/bin/tool" || system.Deferred || system.Unknown {
		t.Fatalf("system-scope direct = %+v", system)
	}
	blockedScript := BackgroundPolicy(base(schema.ExternalInstall{Type: "script", Scope: "system"}, false), host)
	if !blockedScript.Deferred || len(blockedScript.SystemDestinations) != 0 {
		t.Fatalf("system script without consent = %+v, want deferred before a write check", blockedScript)
	}
	missing := BackgroundPolicy(schema.Package{ID: "tool"}, host)
	if !missing.Unknown {
		t.Fatalf("missing recipe = %+v", missing)
	}
	none := BackgroundPolicy(base(schema.ExternalInstall{Type: "direct", Scope: "user", Destination: "~/bin/tool"}, false), Host{OS: "darwin", Arch: "arm64"})
	if !none.Unknown {
		t.Fatalf("unmatched host = %+v", none)
	}
}
