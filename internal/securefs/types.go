package securefs

import "io/fs"

// Kind is the file type a verified path must have.
type Kind int

const (
	// KindFile is a regular file.
	KindFile Kind = iota + 1
	// KindDir is a directory.
	KindDir
	// KindSocket is a unix socket.
	KindSocket
)

// Want is the ownership and mode a path must have.
// ExactMode requires the final component's permission bits to equal Mode.
// ExactGID requires the final component's gid to equal GID.
// Intermediate directories always reject group or other write and special bits.
type Want struct {
	UID, GID  uint32
	Mode      fs.FileMode
	Kind      Kind
	ExactMode bool
	ExactGID  bool
}

// Handle is an open verified file or directory. Later reads use this fd.
type Handle struct {
	fd       int
	dev, ino uint64
}

// Lock is an exclusive non-blocking flock on a regular 0600 file.
type Lock struct {
	fd   int
	dir  int
	name string
	dev  uint64
	ino  uint64
}

// Dir is an open verified directory. Names passed to its methods are looked
// up with openat and O_NOFOLLOW.
type Dir struct {
	fd     int
	parent int
	name   string
	uid    uint32
	gid    uint32
}

// Result describes one atomic write.
type Result struct {
	Created   bool
	Replaced  bool
	Unchanged bool
	SHA256    string
	Dev, Ino  uint64
}

// Check is the post-write observation. Tests may alter it.
type Check struct {
	UID, GID uint32
	Mode     fs.FileMode
	Dev, Ino uint64
	Sum      string
	ACL      bool
}

// Fault injects failures into WriteFileAtomic and WriteStreamAtomic.
type Fault struct {
	FailAt      string
	OnCall      int
	AfterRename func(dirfd int, name string)
	AlterCheck  func(Check) Check
}

// MaxSourceBytes is the default cap for an untrusted policy source.
const MaxSourceBytes int64 = 64 << 10
