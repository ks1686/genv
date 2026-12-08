package helperinstall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"

	"github.com/ks1686/genv/internal/helperpolicy"
	"github.com/ks1686/genv/internal/securefs"
)

func inspect(ctx context.Context, cfg RunConfig) Status {
	l := cfg.Layout
	st := Status{OS: l.OS, RunningVersion: cfg.RunningVersion, State: StateAbsent}
	if cfg.Supervisor != nil {
		st.Supervisor = cfg.Supervisor.Kind()
		if sup, err := cfg.Supervisor.Inspect(ctx); err == nil {
			st.Loaded, st.Enabled, st.Active = sup.Loaded, sup.Enabled, sup.Active
		}
	}
	uid, gid := cfg.TrustedUID, cfg.TrustedGID
	type item struct {
		name, dir, file string
		want            securefs.Want
		check           func(path string, c *Component)
	}
	items := []item{
		{name: "policy-dir", dir: l.PolicyDir, want: dirWant(uid, gid, true)},
		{name: "policy", dir: l.PolicyDir, file: l.PolicyFile, want: fileWant(uid, gid, 0o644), check: func(path string, c *Component) {
			b, err := os.ReadFile(path)
			if err != nil {
				c.OK = false
				c.Problem = err.Error()
				return
			}
			sum := sha256.Sum256(b)
			st.PolicySHA256 = hex.EncodeToString(sum[:])
			pol, issues := helperpolicy.Load(b, cfg.Host)
			if len(issues) > 0 {
				st.PolicyIssues = issues
				c.OK = false
				c.Problem = issues[0].Field + ": " + issues[0].Message
				return
			}
			summ := pol.Summary()
			st.Policy = &summ
		}},
		{name: "binary", dir: l.BinaryDir, file: l.BinaryFile, want: fileWant(uid, gid, 0o755), check: func(path string, c *Component) {
			b, err := os.ReadFile(path)
			if err != nil {
				c.OK = false
				c.Problem = err.Error()
				return
			}
			sum := sha256.Sum256(b)
			st.BinarySHA256 = hex.EncodeToString(sum[:])
			st.InstalledVersion = readVersion(b)
			st.VersionRelation = versionRelation(st.InstalledVersion, cfg.RunningVersion)
			if cfg.OpenExe != nil {
				if f, err := cfg.OpenExe(); err == nil {
					rb, rerr := io.ReadAll(f)
					if rerr == nil {
						rsum := sha256.Sum256(rb)
						st.BinaryMatchesRunning = hex.EncodeToString(rsum[:]) == st.BinarySHA256
					}
				}
			}
		}},
		{name: "unit", dir: l.UnitDir, file: l.UnitFile, want: fileWant(uid, gid, 0o644), check: func(path string, c *Component) {
			b, err := os.ReadFile(path)
			if err != nil {
				c.OK = false
				c.Problem = err.Error()
				return
			}
			if string(b) != string(unitBytes(l.OS)) {
				c.OK = false
				c.Problem = "content does not match"
			}
		}},
	}
	present, insecure, drifted := 0, false, false
	for _, it := range items {
		c := Component{Name: it.name, Path: l.Path(it.dir, it.file)}
		_, err := os.Lstat(c.Path)
		if err != nil {
			c.Present = false
			c.OK = true
			st.Components = append(st.Components, c)
			continue
		}
		c.Present = true
		present++
		rel := l.rel(it.dir)
		if it.file != "" {
			rel = l.rel(it.dir + "/" + it.file)
		}
		h, verr := securefs.VerifyChainFrom(l.fsRoot(), rel, it.want)
		if verr != nil {
			c.OK = false
			c.Problem = verr.Error()
			if os.IsNotExist(verr) {
				c.Present = false
				c.OK = true
				present--
			} else {
				insecure = true
			}
			st.Components = append(st.Components, c)
			continue
		}
		_ = h.Close()
		c.OK = true
		if it.check != nil {
			it.check(c.Path, &c)
			if !c.OK {
				drifted = true
			}
		}
		st.Components = append(st.Components, c)
	}
	switch {
	case insecure:
		st.State = StateInsecure
	case present == 0:
		st.State = StateAbsent
	case present < len(items):
		st.State = StatePartial
	case drifted:
		st.State = StateDrifted
	case st.Active:
		st.State = StateActive
	default:
		st.State = StateInactive
	}
	return st
}
