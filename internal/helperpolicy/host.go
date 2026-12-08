package helperpolicy

import (
	"fmt"
	"os/user"
	"strconv"
	"time"
)

// HostFor returns the production host view for goos ("linux" or "darwin").
func HostFor(goos string) Host {
	min := uint32(1000)
	if goos == "darwin" {
		min = 501
	}
	return Host{
		OS:           goos,
		MinCallerUID: min,
		LookupUser:   lookupUser,
		LookupUID:    lookupUID,
		LoadLocation: time.LoadLocation,
	}
}

func lookupUser(name string) (uint32, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("uid %q: %w", u.Uid, err)
	}
	return uint32(n), nil
}

func lookupUID(uid uint32) (string, error) {
	u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10))
	if err != nil {
		return "", err
	}
	return u.Username, nil
}
