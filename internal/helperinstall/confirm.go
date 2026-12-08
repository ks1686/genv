package helperinstall

import (
	"fmt"
	"io/fs"
	"strings"
)

// ConfirmInput is the confirmation decision for helper install.
// Pins, when both are set, must match the printed hashes. There is no bare yes flag.
type ConfirmInput struct {
	Interactive          bool
	Answer               string
	EOF                  bool
	PolicyPin, BinaryPin string
	PolicySum, BinarySum string
}

// DecideConfirm reports whether install may write, and the exit code when it may not.
// Exit 1 is only the non-interactive case that is missing a pin.
// A pin mismatch is exit 3. An explicit decline is exit 0. EOF is exit 4.
func DecideConfirm(in ConfirmInput) (bool, int) {
	if in.PolicyPin != "" && in.BinaryPin != "" {
		if !hashEqual(in.PolicyPin, in.PolicySum) || !hashEqual(in.BinaryPin, in.BinarySum) {
			return false, 3
		}
		return true, 0
	}
	if !in.Interactive {
		return false, 1
	}
	answer := strings.TrimSpace(in.Answer)
	if answer == "y" || answer == "Y" {
		return true, 0
	}
	if in.EOF && answer == "" {
		return false, 4
	}
	// A typed answer other than yes, or a blank Enter, is an explicit decline.
	return false, 0
}

func hashEqual(pin, sum string) bool {
	return strings.EqualFold(strings.TrimSpace(pin), strings.TrimSpace(sum))
}

// SourceBinaryWarning is the macOS note that the source binary is writable by
// someone other than root or the invoking user. It does not refuse the install.
// Other operating systems print nothing.
func SourceBinaryWarning(goos, path string, uid, gid uint32, mode fs.FileMode, invokingUID uint32) string {
	if goos != "darwin" {
		return ""
	}
	perm := mode.Perm()
	third := uid != 0 && uid != invokingUID
	groupWrite := perm&0o020 != 0 && gid != 0
	world := perm&0o002 != 0
	if !third && !groupWrite && !world {
		return ""
	}
	who := "other"
	switch {
	case third:
		who = "owner"
	case groupWrite:
		who = "group"
	}
	return fmt.Sprintf("warning: source binary %s is writable by %s; the printed hash is only as trustworthy as that binary", path, who)
}
