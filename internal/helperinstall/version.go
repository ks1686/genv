package helperinstall

import (
	"bytes"
	"debug/buildinfo"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// readVersion reads the embedded version of a helper binary. Tests replace it.
var readVersion = embeddedVersion

func embeddedVersion(data []byte) string {
	bi, err := buildinfo.Read(bytes.NewReader(data))
	if err != nil || bi == nil {
		return ""
	}
	for _, s := range bi.Settings {
		if s.Key == "-ldflags" {
			if v := ldflagVersion(s.Value); v != "" {
				return v
			}
		}
	}
	return bi.Main.Version
}

func ldflagVersion(flags string) string {
	const key = "main.version="
	i := strings.Index(flags, key)
	if i < 0 {
		return ""
	}
	rest := flags[i+len(key):]
	if cut := strings.IndexAny(rest, " \t"); cut >= 0 {
		rest = rest[:cut]
	}
	return strings.Trim(rest, `"'`)
}

// pseudoVersion matches the version Go derives from a commit. Release builds use
// -trimpath, which leaves the real version out of the build information.
var pseudoVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+-(?:[0-9A-Za-z.]+\.)?([0-9]{14})-[0-9a-f]{12}(?:\+dirty)?$`)

// compareBinary compares an installed helper with the running genv: the same
// bytes are the same version, and two release builds are ordered by commit time.
func compareBinary(installed []byte, cfg RunConfig) (version, relation string, matches bool) {
	version = readVersion(installed)
	var running []byte
	if cfg.OpenExe != nil {
		if f, err := cfg.OpenExe(); err == nil {
			// Read without moving the offset: install may be reading the same file.
			if running, err = io.ReadAll(io.NewSectionReader(f, 0, math.MaxInt64)); err != nil {
				running = nil
			}
		}
	}
	if len(running) > 0 {
		if bytes.Equal(installed, running) {
			if cfg.RunningVersion != "" {
				version = cfg.RunningVersion
			}
			return version, "same", true
		}
		a, b := pseudoVersion.FindStringSubmatch(version), pseudoVersion.FindStringSubmatch(readVersion(running))
		if a != nil && b != nil {
			switch {
			case a[1] < b[1]:
				return version, "upgrade", false
			case a[1] > b[1]:
				return version, "downgrade", false
			}
			return version, "differs", false
		}
	}
	return version, versionRelation(version, cfg.RunningVersion), false
}

// versionRelation compares an installed helper with the running genv.
// A newer installed copy is a downgrade. Versions that are not dotted numbers differ.
func versionRelation(installed, running string) string {
	if installed == "" || running == "" {
		if installed == running {
			return "same"
		}
		return "differs"
	}
	if installed == running {
		return "same"
	}
	ai, ok1 := parseVer(installed)
	ar, ok2 := parseVer(running)
	if !ok1 || !ok2 {
		return "differs"
	}
	c := cmpVer(ai, ar)
	switch {
	case c > 0:
		return "downgrade"
	case c < 0:
		return "upgrade"
	default:
		return "same"
	}
}

func parseVer(s string) ([]int, bool) {
	s = strings.TrimPrefix(s, "v")
	parts := strings.Split(s, ".")
	if len(parts) == 0 {
		return nil, false
	}
	out := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nil, false
		}
		out[i] = n
	}
	return out, true
}

func cmpVer(a, b []int) int {
	n := len(a)
	if len(b) > n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		av, bv := 0, 0
		if i < len(a) {
			av = a[i]
		}
		if i < len(b) {
			bv = b[i]
		}
		if av > bv {
			return 1
		}
		if av < bv {
			return -1
		}
	}
	return 0
}
