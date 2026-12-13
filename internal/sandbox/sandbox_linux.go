package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"syscall"
	"unsafe"
)

// childEnv carries a Spec to the sandbox's first process: this program
// again, in new namespaces, which mounts its root and runs the command.
const childEnv = "EVERYTHING_SANDBOX_SPEC"

func init() {
	if s, ok := os.LookupEnv(childEnv); ok {
		child(s)
	}
}

// Linux capabilities the first process needs: mounts and hostname, and
// bringing up loopback. It gives them up before running the command.
const (
	capNetAdmin = 12
	capSysAdmin = 21
)

// command runs s in new user, mount, PID, IPC, UTS and, without
// Network, network namespaces, as the same user. Its root is a tmpfs
// with the system's directories read-only, s.Readable read-only,
// s.Writable read-write, a fresh /tmp, /dev and /proc.
// UserDirs is nothing here: only macOS has per-user directories tools
// write to whatever TMPDIR says.
func UserDirs() []string { return nil }

// Env is what a command here needs in its environment besides its own:
// nothing, as the system's compilers find their own headers.
func Env() []string { return nil }

func command(ctx context.Context, s Spec) (*exec.Cmd, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	c := exec.CommandContext(ctx, "/proc/self/exe")
	c.Args = []string{"everything-sandbox"}
	c.Env = []string{childEnv + "=" + string(b)}
	c.Dir = "/"
	flags := syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS | syscall.CLONE_NEWPID | syscall.CLONE_NEWIPC | syscall.CLONE_NEWUTS
	if !s.Network {
		flags |= syscall.CLONE_NEWNET
	}
	uid, gid := os.Getuid(), os.Getgid()
	c.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  uintptr(flags),
		UidMappings: []syscall.SysProcIDMap{{ContainerID: uid, HostID: uid, Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: gid, HostID: gid, Size: 1}},
		AmbientCaps: []uintptr{capSysAdmin, capNetAdmin},
		Pdeathsig:   syscall.SIGKILL,
	}
	return c, nil
}

// systemDirs are the host's, read-only in every sandbox.
var systemDirs = []string{"/bin", "/sbin", "/usr", "/lib", "/lib32", "/lib64", "/libx32", "/etc"}

// child sets up the sandbox and runs the command in it. It never
// returns.
func child(js string) {
	runtime.LockOSThread()
	var s Spec
	if err := json.Unmarshal([]byte(js), &s); err != nil {
		die("spec: %v", err)
	}
	if err := setup(&s); err != nil {
		die("%v", err)
	}
	// Give up the capabilities: with none ambient, the command starts
	// with none.
	const prCapAmbient, prCapAmbientClearAll, prSetNoNewPrivs = 47, 4, 38
	if _, _, e := syscall.RawSyscall6(syscall.SYS_PRCTL, prCapAmbient, prCapAmbientClearAll, 0, 0, 0, 0); e != 0 {
		die("dropping capabilities: %v", e)
	}
	if _, _, e := syscall.RawSyscall6(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0, 0, 0, 0); e != 0 {
		die("no_new_privs: %v", e)
	}
	err := syscall.Exec(s.Args[0], s.Args, s.Env)
	die("%s: %v", s.Args[0], err)
}

func die(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "everything sandbox: "+format+"\n", args...)
	os.Exit(125)
}

func setup(s *Spec) error {
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("making mounts private: %w", err)
	}
	root := filepath.Join(s.Writable[0], ".root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	if err := syscall.Mount("tmpfs", root, "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode=0755"); err != nil {
		return fmt.Errorf("root tmpfs: %w", err)
	}
	for _, d := range systemDirs {
		fi, err := os.Lstat(d)
		if err != nil {
			continue
		}
		dst := filepath.Join(root, d)
		if fi.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(d)
			if err != nil {
				return err
			}
			if err := os.Symlink(target, dst); err != nil {
				return err
			}
			continue
		}
		if err := bind(d, dst, true, true); err != nil {
			return err
		}
	}
	if err := devices(root); err != nil {
		return err
	}
	proc := filepath.Join(root, "proc")
	if err := os.Mkdir(proc, 0o555); err != nil {
		return err
	}
	if err := syscall.Mount("proc", proc, "proc", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, ""); err != nil {
		// Some containers won't mount a new proc: use theirs.
		if err := bind("/proc", proc, false, true); err != nil {
			return fmt.Errorf("/proc: %w", err)
		}
	}
	tmp := filepath.Join(root, "tmp")
	if err := os.Mkdir(tmp, 0o755); err != nil {
		return err
	}
	if err := syscall.Mount("tmpfs", tmp, "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode=1777"); err != nil {
		return fmt.Errorf("/tmp: %w", err)
	}
	type mnt struct {
		dir string
		ro  bool
	}
	var mnts []mnt
	for _, d := range s.Readable {
		mnts = append(mnts, mnt{d, true})
	}
	for _, d := range s.Writable {
		mnts = append(mnts, mnt{d, false})
	}
	// Parents before what's inside them.
	sort.SliceStable(mnts, func(i, j int) bool { return len(mnts[i].dir) < len(mnts[j].dir) })
	for _, m := range mnts {
		if _, err := os.Stat(m.dir); err != nil {
			continue
		}
		if err := bind(m.dir, filepath.Join(root, m.dir), m.ro, false); err != nil {
			return err
		}
	}
	if !s.Network {
		if err := loopbackUp(); err != nil {
			return fmt.Errorf("loopback: %w", err)
		}
	}
	if err := syscall.Sethostname([]byte("sandbox")); err != nil {
		return fmt.Errorf("hostname: %w", err)
	}
	if err := os.Chdir(root); err != nil {
		return err
	}
	if err := syscall.PivotRoot(".", "."); err != nil {
		return fmt.Errorf("pivot_root: %w", err)
	}
	if err := syscall.Unmount(".", syscall.MNT_DETACH); err != nil {
		return fmt.Errorf("detaching the old root: %w", err)
	}
	if err := os.Chdir("/"); err != nil {
		return err
	}
	// The root itself holds nothing to write.
	syscall.Mount("", "/", "", syscall.MS_REMOUNT|syscall.MS_RDONLY|syscall.MS_NOSUID|syscall.MS_NODEV, "")
	return os.Chdir(s.Dir)
}

// bind mounts src at dst, read-only when ro.
func bind(src, dst string, ro, rec bool) error {
	fi, err := os.Stat(src)
	if err != nil {
		return err
	}
	if fi.IsDir() {
		err = os.MkdirAll(dst, 0o755)
	} else {
		if err = os.MkdirAll(filepath.Dir(dst), 0o755); err == nil {
			var f *os.File
			if f, err = os.OpenFile(dst, os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
				f.Close()
			}
		}
	}
	if err != nil {
		return err
	}
	flags := uintptr(syscall.MS_BIND)
	if rec {
		flags |= syscall.MS_REC
	}
	if err := syscall.Mount(src, dst, "", flags, ""); err != nil {
		return fmt.Errorf("mounting %s: %w", src, err)
	}
	if !ro {
		return nil
	}
	// A remount in a user namespace has to keep the flags it can't
	// change.
	var st syscall.Statfs_t
	if err := syscall.Statfs(dst, &st); err != nil {
		return err
	}
	flags = syscall.MS_BIND | syscall.MS_REMOUNT | syscall.MS_RDONLY
	for _, f := range []struct{ st, ms int64 }{
		{2, syscall.MS_NOSUID}, {4, syscall.MS_NODEV}, {8, syscall.MS_NOEXEC},
		{0x400, syscall.MS_NOATIME}, {0x800, syscall.MS_NODIRATIME}, {0x1000, syscall.MS_RELATIME},
	} {
		if int64(st.Flags)&f.st != 0 {
			flags |= uintptr(f.ms)
		}
	}
	if err := syscall.Mount("", dst, "", flags, ""); err != nil {
		return fmt.Errorf("making %s read-only: %w", src, err)
	}
	return nil
}

// devices makes /dev: a tmpfs with the host's harmless devices.
func devices(root string) error {
	dev := filepath.Join(root, "dev")
	if err := os.Mkdir(dev, 0o755); err != nil {
		return err
	}
	if err := syscall.Mount("tmpfs", dev, "tmpfs", syscall.MS_NOSUID|syscall.MS_NOEXEC, "mode=0755"); err != nil {
		return fmt.Errorf("/dev: %w", err)
	}
	for _, d := range []string{"null", "zero", "full", "random", "urandom", "tty"} {
		if err := bind("/dev/"+d, filepath.Join(dev, d), false, false); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	for name, target := range map[string]string{"fd": "/proc/self/fd", "stdin": "/proc/self/fd/0", "stdout": "/proc/self/fd/1", "stderr": "/proc/self/fd/2"} {
		if err := os.Symlink(target, filepath.Join(dev, name)); err != nil {
			return err
		}
	}
	shm := filepath.Join(dev, "shm")
	if err := os.Mkdir(shm, 0o1777); err != nil {
		return err
	}
	return syscall.Mount("tmpfs", shm, "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode=1777")
}

// loopbackUp brings up lo, the one interface a new network namespace
// has.
func loopbackUp() error {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	var ifr struct {
		name  [syscall.IFNAMSIZ]byte
		flags uint16
		_     [22]byte
	}
	copy(ifr.name[:], "lo")
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.SIOCGIFFLAGS, uintptr(unsafe.Pointer(&ifr))); e != 0 {
		return e
	}
	ifr.flags |= syscall.IFF_UP
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.SIOCSIFFLAGS, uintptr(unsafe.Pointer(&ifr))); e != 0 {
		return e
	}
	return nil
}
