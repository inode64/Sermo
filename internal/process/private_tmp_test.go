package process

import (
	"errors"
	"io/fs"
	"reflect"
	"syscall"
	"testing"

	"sermo/internal/servicemgr"
)

// mountinfo as a php-fpm unit saw it after its /tmp/systemd-private-* directory
// was deleted: the host /tmp underneath, the deleted private /tmp on top, and
// the private /var/tmp still in place.
const lostPrivateTmpMountInfo = "790 780 0:31 / /tmp rw,nosuid,nodev - tmpfs tmpfs rw\n" +
	"812 790 0:31 /systemd-private-1a-php-fpm@8.4.service-GD5BVE/tmp//deleted /tmp rw,nosuid,nodev - tmpfs tmpfs rw\n" +
	"813 781 8:2 /var/tmp/systemd-private-1a-php-fpm@8.4.service-5OjSqR/tmp /var/tmp rw - ext4 /dev/root rw\n"

const intactPrivateTmpMountInfo = "790 780 0:31 / /tmp rw - tmpfs tmpfs rw\n" +
	"812 790 0:31 /systemd-private-1a-apache2.service-Ab12Cd/tmp /tmp rw - tmpfs tmpfs rw\n"

// A deleted directory the kernel marks outside the PrivateTmp mounts (a bind
// mount of the unit's own) is not this condition.
const otherDeletedMountInfo = "820 780 8:2 /srv/old//deleted /srv rw - ext4 /dev/root rw\n"

func TestLostPrivateTmpIn(t *testing.T) {
	links := map[string]string{
		"/proc/self/ns/mnt": "mnt:[4026531841]",
		"/proc/10/ns/mnt":   "mnt:[4026532900]",
		"/proc/11/ns/mnt":   "mnt:[4026532900]", // the same unit's worker
		"/proc/20/ns/mnt":   "mnt:[4026531841]", // host namespace: no PrivateTmp
		"/proc/30/ns/mnt":   "mnt:[4026533000]",
		"/proc/40/ns/mnt":   "mnt:[4026533100]",
	}
	files := map[string]string{
		"/proc/10/mountinfo": lostPrivateTmpMountInfo,
		"/proc/20/mountinfo": lostPrivateTmpMountInfo, // never read: host namespace
		"/proc/30/mountinfo": intactPrivateTmpMountInfo,
		"/proc/40/mountinfo": otherDeletedMountInfo,
	}
	reads := map[string]int{}
	s := privateTmpScanner{
		readLink: func(path string) (string, error) {
			if link, ok := links[path]; ok {
				return link, nil
			}
			return "", fs.ErrNotExist
		},
		readFile: func(path string) ([]byte, error) {
			reads[path]++
			if data, ok := files[path]; ok {
				return []byte(data), nil
			}
			return nil, fs.ErrNotExist
		},
	}
	for name, tc := range map[string]struct {
		procs []Process
		want  []LostPrivateTmp
	}{
		"lost /tmp, read once per namespace": {
			procs: []Process{{PID: 10}, {PID: 11}},
			want:  []LostPrivateTmp{{PID: 10, MountPoint: "/tmp", Root: "/systemd-private-1a-php-fpm@8.4.service-GD5BVE/tmp//deleted"}},
		},
		"host namespace":                 {procs: []Process{{PID: 20}}},
		"intact private tmp":             {procs: []Process{{PID: 30}}},
		"other deleted mount":            {procs: []Process{{PID: 40}}},
		"process gone during the scan":   {procs: []Process{{PID: 99}}},
		"delegated and external skipped": {procs: []Process{{PID: 10, Delegated: true}, {PID: 11, External: true}}},
	} {
		t.Run(name, func(t *testing.T) {
			clear(reads)
			got, err := s.lost(Discoverer{}, tc.procs)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("lost() = %+v, %v; want %+v", got, err, tc.want)
			}
			if reads["/proc/11/mountinfo"] != 0 || reads["/proc/20/mountinfo"] != 0 {
				t.Fatalf("read a namespace twice or the host's: %v", reads)
			}
		})
	}
}

// The processes of a container's guest descend from the container's service, but
// the guest's own systemd made their private /tmp: restarting the service for
// one would reboot the guest. Nothing else that runs in another group, or in one
// that cannot be told, may hide a loss.
func TestLostPrivateTmpInSkipsAContainerGuest(t *testing.T) {
	const unit = "pve-container@101.service"
	const unitCgroup = "0::/system.slice/system-pve\\x2dcontainer.slice/" + unit
	s := privateTmpScanner{
		readLink: func(path string) (string, error) {
			if path == "/proc/200/ns/mnt" {
				return "mnt:[2]", nil
			}
			return "mnt:[1]", nil
		},
		readFile: func(string) ([]byte, error) { return []byte(lostPrivateTmpMountInfo), nil },
	}
	for name, tc := range map[string]struct {
		cgroup string
		seeds  []int
		want   int
	}{
		"guest's service":           {cgroup: "0::/lxc/101/ns/system.slice/nginx.service", seeds: []int{100}},
		"guest's init":              {cgroup: "0::/lxc/101/ns/init.scope", seeds: []int{100}},
		"child in the unit's group": {cgroup: unitCgroup, seeds: []int{100}, want: 1},
		"unknown group":             {seeds: []int{100}, want: 1},
		// What the backend names is the service's own process wherever it runs.
		"named daemon in another unit": {cgroup: "0::/system.slice/other.service", seeds: []int{100, 200}, want: 1},
	} {
		t.Run(name, func(t *testing.T) {
			d := Discoverer{
				Reader: fakeReader{ids: map[int]Identity{
					100: {PID: 100, PPID: 1, Exe: "/usr/bin/lxc-start", ExeOK: true, Cgroup: unitCgroup},
					200: {PID: 200, PPID: 100, UID: 100000, Exe: "/usr/sbin/nginx", ExeOK: true, Cgroup: tc.cgroup},
				}},
				ResolveUser:      fakeUsers(nil),
				BackendPIDs:      func() []int { return tc.seeds },
				ProcessOwnership: func(id Identity) (bool, bool) { return servicemgr.CgroupOwnership(id.Cgroup, unit) },
			}
			procs, _ := d.Discover(nil)
			if len(procs) != 2 {
				t.Fatalf("Discover() = %+v, want both processes", procs)
			}
			got, err := s.lost(d, procs)
			if err != nil || len(got) != tc.want {
				t.Fatalf("lost() = %+v, %v; want %d", got, err, tc.want)
			}
		})
	}
}

// A process that exits after its namespace link was read has no mount table
// left: the kernel answers EINVAL, or ESRCH once the process is reaped. Its
// sibling still shows the namespace both shared.
func TestLostPrivateTmpInSkipsAProcessExitingMidScan(t *testing.T) {
	for _, exited := range []error{syscall.EINVAL, syscall.ESRCH} {
		s := privateTmpScanner{
			readLink: func(path string) (string, error) {
				if path == "/proc/self/ns/mnt" {
					return "mnt:[1]", nil
				}
				return "mnt:[2]", nil
			},
			readFile: func(path string) ([]byte, error) {
				if path == "/proc/10/mountinfo" {
					return nil, &fs.PathError{Op: "open", Path: path, Err: exited}
				}
				return []byte(lostPrivateTmpMountInfo), nil
			},
		}
		got, err := s.lost(Discoverer{}, []Process{{PID: 10}, {PID: 11}})
		if err != nil || len(got) != 1 || got[0].PID != 11 {
			t.Fatalf("lost() with %v = %+v, %v; want only pid 11", exited, got, err)
		}
	}
}

// A process reaped while its namespace link is read answers EACCES once and is
// missing afterwards; a denial that lasts still fails the scan.
func TestLostPrivateTmpInTellsAReapedProcessFromADenial(t *testing.T) {
	for name, tc := range map[string]struct {
		second error
		fails  bool
	}{
		"reaped": {second: syscall.ENOENT},
		"denied": {second: syscall.EACCES, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			reads := 0
			s := privateTmpScanner{
				readLink: func(path string) (string, error) {
					switch path {
					case "/proc/self/ns/mnt":
						return "mnt:[1]", nil
					case "/proc/10/ns/mnt":
						reads++
						if reads == 1 {
							return "", &fs.PathError{Op: "readlink", Path: path, Err: syscall.EACCES}
						}
						return "", &fs.PathError{Op: "readlink", Path: path, Err: tc.second}
					}
					return "mnt:[2]", nil
				},
				readFile: func(string) ([]byte, error) { return []byte(lostPrivateTmpMountInfo), nil },
			}
			got, err := s.lost(Discoverer{}, []Process{{PID: 10}, {PID: 11}})
			if (err != nil) != tc.fails || !tc.fails && (len(got) != 1 || got[0].PID != 11) {
				t.Fatalf("lost() = %+v, %v; want fails=%v or only pid 11", got, err, tc.fails)
			}
		})
	}
}

// An unreadable namespace or mount table proves nothing, so the scan fails
// instead of reporting a clean unit.
func TestLostPrivateTmpInReadErrors(t *testing.T) {
	denied := errors.New("permission denied")
	for name, s := range map[string]privateTmpScanner{
		"own namespace": {readLink: func(string) (string, error) { return "", denied }},
		"process namespace": {readLink: func(path string) (string, error) {
			if path == "/proc/self/ns/mnt" {
				return "mnt:[1]", nil
			}
			return "", denied
		}},
		"mountinfo": {
			readLink: func(path string) (string, error) {
				if path == "/proc/self/ns/mnt" {
					return "mnt:[1]", nil
				}
				return "mnt:[2]", nil
			},
			readFile: func(string) ([]byte, error) { return nil, denied },
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := s.lost(Discoverer{}, []Process{{PID: 10}}); err == nil {
				t.Fatalf("lost() = %+v, want an error", got)
			}
		})
	}
}
