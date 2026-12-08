package helperinstall

import (
	"bytes"
	"debug/buildinfo"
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
