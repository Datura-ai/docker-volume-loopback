package manager

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ashald/docker-volume-loopback/context"
)

func TestIsMountPoint(t *testing.T) {
	tests := []struct {
		name      string
		command   string
		mounted   bool
		wantError bool
	}{
		{name: "mounted", command: "printf '/mnt/recovery-test\\n'", mounted: true},
		{name: "not mounted", command: "exit 1"},
		{name: "inspection failed", command: "echo 'cannot read mount table' >&2; exit 1", wantError: true},
		{name: "unexpected exit", command: "exit 2", wantError: true},
		{name: "empty success", command: "exit 0", wantError: true},
		{name: "missing command", wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bin := t.TempDir()
			if tt.command != "" {
				if err := os.WriteFile(filepath.Join(bin, "findmnt"), []byte("#!/bin/sh\n"+tt.command+"\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", bin)

			mounted, err := isMountPoint("/mnt/recovery-test")

			if mounted != tt.mounted || (err != nil) != tt.wantError {
				t.Fatalf("got mounted=%v, err=%v; want mounted=%v, error=%v", mounted, err, tt.mounted, tt.wantError)
			}
		})
	}
}

func TestLoopDeviceFromLosetupTakesTheDevicePathOnly(t *testing.T) {
	for name, tc := range map[string]struct {
		output string
		want   string
		fails  bool
	}{
		"plain":            {output: "/dev/loop7\n", want: "/dev/loop7"},
		"warning first":    {output: "losetup: /data/v.img: Warning: file does not fit into a 4096-byte sector\n/dev/loop12", want: "/dev/loop12"},
		"empty":            {output: "", fails: true},
		"not a device":     {output: "losetup: cannot find an unused loop device", fails: true},
		"device then junk": {output: "/dev/loop3\nsomething else", fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := loopDeviceFromLosetup(tc.output)
			if tc.fails {
				if err == nil {
					t.Fatalf("accepted %q as %q", tc.output, got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestMountBelongsToDataFileReadsTheSourceFromStdoutOnly(t *testing.T) {
	tests := []struct {
		name      string
		findmnt   string
		losetup   string
		belongs   bool
		wantError bool
	}{
		{name: "same device", findmnt: "printf '/dev/loop7\\n'", belongs: true},
		{name: "warning on stderr", findmnt: "echo 'findmnt: some warning' >&2; printf '/dev/loop7\\n'", belongs: true},
		{name: "losetup warning on stderr", findmnt: "printf '/dev/loop7\\n'", losetup: "echo 'losetup: some warning' >&2; printf '/dev/loop7\\n'", belongs: true},
		{name: "foreign device", findmnt: "printf '/dev/loop8\\n'"},
		{name: "findmnt failed", findmnt: "echo 'cannot read mount table' >&2; exit 1", wantError: true},
		{name: "losetup failed", findmnt: "printf '/dev/loop7\\n'", losetup: "echo 'losetup: cannot read /dev/loop-control' >&2; exit 1", wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bin := t.TempDir()
			if tt.losetup == "" {
				tt.losetup = "printf '/dev/loop7\\n'"
			}
			for name, body := range map[string]string{"findmnt": tt.findmnt, "losetup": tt.losetup} {
				if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", bin)

			belongs, err := mountBelongsToDataFile("/mnt/recovery-test", "/data/recovery-test")

			if belongs != tt.belongs || (err != nil) != tt.wantError {
				t.Fatalf("got belongs=%v, err=%v; want belongs=%v, error=%v", belongs, err, tt.belongs, tt.wantError)
			}
			if tt.wantError && !strings.Contains(err.Error(), "cannot read") {
				t.Fatalf("error does not carry the command's stderr: %v", err)
			}
		})
	}
}

// fakeLoopDevice stands in for an open /dev/loopN: what LOOP_GET_STATUS64 would answer, and
// whether the kernel holds it for a mount, and whether LOOP_CLR_FD was issued on the same handle
// before it was closed
type fakeLoopDevice struct {
	backing   fileIdentity
	statusErr error
	claimed   bool
	claimErr  error
	detachErr error
	detached  *bool
	closed    *bool
	onDetach  func()
}

func (d fakeLoopDevice) BackingFile() (fileIdentity, error) { return d.backing, d.statusErr }
func (d fakeLoopDevice) Claimed() (bool, error)             { return d.claimed, d.claimErr }
func (d fakeLoopDevice) Close() error                       { *d.closed = true; return nil }
func (d fakeLoopDevice) Detach() error {
	*d.detached = true
	if d.onDetach != nil {
		d.onDetach()
	}
	return d.detachErr
}

func TestDetachLoopIfBackedByDetachesOnlyTheVerifiedBackingFile(t *testing.T) {
	ours := fileIdentity{Device: 2049, Inode: 301}
	tests := []struct {
		name         string
		device       fakeLoopDevice
		openErr      error
		wantDetached bool
		wantMounted  bool
		wantError    bool
	}{
		{name: "ours", device: fakeLoopDevice{backing: ours}, wantDetached: true},
		// mounted here or in another mount namespace: the kernel holds it, so it stays
		{name: "ours and mounted", device: fakeLoopDevice{backing: ours, claimed: true}, wantMounted: true},
		{name: "mount state unreadable", device: fakeLoopDevice{backing: ours, claimErr: errors.New("open failed")}, wantError: true},
		{name: "another image's and mounted", device: fakeLoopDevice{backing: fileIdentity{Device: 2049, Inode: 302}, claimed: true}},
		// the number was freed and given to another image between the listing and this open
		{name: "recycled to another image", device: fakeLoopDevice{backing: fileIdentity{Device: 2049, Inode: 302}}},
		{name: "freed meanwhile", device: fakeLoopDevice{statusErr: errLoopDeviceFree}},
		{name: "device node gone", openErr: os.ErrNotExist},
		{name: "open refused", openErr: errors.New("permission denied"), wantError: true},
		{name: "status failed", device: fakeLoopDevice{statusErr: errors.New("ioctl failed")}, wantError: true},
		{name: "detach failed", device: fakeLoopDevice{backing: ours, detachErr: errors.New("busy")}, wantDetached: true, wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var detached, closed bool
			tt.device.detached, tt.device.closed = &detached, &closed
			openLoopDevice = func(string) (loopDevice, error) {
				if tt.openErr != nil {
					return nil, tt.openErr
				}
				return tt.device, nil
			}
			t.Cleanup(func() { openLoopDevice = openLoopDeviceIoctl })

			ok, mounted, err := detachLoopIfBackedBy("/dev/loop7", ours)

			if (err != nil) != tt.wantError || detached != tt.wantDetached || ok != (tt.wantDetached && err == nil) || mounted != tt.wantMounted {
				t.Fatalf("got ok=%v mounted=%v err=%v detached=%v; want detached=%v mounted=%v error=%v",
					ok, mounted, err, detached, tt.wantDetached, tt.wantMounted, tt.wantError)
			}
			if tt.openErr == nil && !closed {
				t.Fatal("the loop device handle was not closed")
			}
		})
	}
}

func TestDetachStrayLoopsDetachesOnlyTheUnmountedDevices(t *testing.T) {
	tests := []struct {
		name      string
		losetup   string
		mounted   []string // held by the kernel for a mount, in whichever mount namespace
		claimErr  error
		detached  []string
		inUse     bool
		wantError bool
	}{
		{name: "no devices", losetup: "exit 0"},
		{name: "stray device", losetup: "printf '/dev/loop7\\n'", detached: []string{"/dev/loop7"}},
		{name: "mounted device", losetup: "printf '/dev/loop7\\n'", mounted: []string{"/dev/loop7"}, inUse: true},
		{name: "one of two stray", losetup: "printf '/dev/loop7\\n/dev/loop8\\n'",
			mounted: []string{"/dev/loop7"}, detached: []string{"/dev/loop8"}, inUse: true},
		{name: "losetup failed", losetup: "echo 'losetup: cannot open' >&2; exit 1", wantError: true},
		{name: "mount state unreadable", losetup: "printf '/dev/loop7\\n'", claimErr: errors.New("open failed"), wantError: true},
		{name: "not a device", losetup: "printf 'junk\\n'", wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "losetup"), []byte("#!/bin/sh\n"+tt.losetup+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)
			dataFile := filepath.Join(t.TempDir(), "recovery-test")
			if err := os.WriteFile(dataFile, nil, 0600); err != nil {
				t.Fatal(err)
			}
			backing, err := fileIdentityOf(dataFile)
			if err != nil {
				t.Fatal(err)
			}
			var detached []string
			openLoopDevice = func(device string) (loopDevice, error) {
				mounted := strings.Contains(" "+strings.Join(tt.mounted, " ")+" ", " "+device+" ")
				return fakeLoopDevice{backing: backing, claimed: mounted, claimErr: tt.claimErr,
					detached: new(bool), closed: new(bool), onDetach: func() { detached = append(detached, device) }}, nil
			}
			t.Cleanup(func() { openLoopDevice = openLoopDeviceIoctl })

			inUse, err := detachStrayLoops(context.New(), dataFile)

			if (err != nil) != tt.wantError || inUse != tt.inUse {
				t.Fatalf("got inUse=%v err=%v; want inUse=%v error=%v", inUse, err, tt.inUse, tt.wantError)
			}
			if strings.Join(detached, " ") != strings.Join(tt.detached, " ") {
				t.Fatalf("detached %v; want %v", detached, tt.detached)
			}
		})
	}
}
