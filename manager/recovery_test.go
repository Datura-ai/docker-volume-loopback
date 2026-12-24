package manager

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ashald/docker-volume-loopback/context"
)

const interruptedVolumeName = "interrupted-test"

// interruptedAttach is the state a plugin killed between `losetup --find --show` and `mount`
// leaves: the lease, an empty mount-point dir, and /dev/loop7 attached to the data file with no
// kernel mount. The fake losetup lists the device until the fake loop handle detaches it; the fake
// findmnt knows no mounts. The kernel holds /dev/loop7 for a mount while the "mounted" marker
// exists (unless "foreign" says the mount is another device's), or while "other-namespace" exists:
// a mount of it that only another mount namespace has.
type interruptedAttach struct {
	manager   Manager
	dataFile  string
	detachErr error
	claimErr  error
	detaches  int
}

func newInterruptedAttach(t *testing.T, lease string) *interruptedAttach {
	t.Helper()
	root := t.TempDir()
	state := &interruptedAttach{dataFile: filepath.Join(root, "data", interruptedVolumeName), manager: Manager{
		dataDir:  filepath.Join(root, "data"),
		stateDir: filepath.Join(root, "state"),
		mountDir: filepath.Join(root, "mounts"),
	}}
	attached := filepath.Join(root, "attached")
	for _, dir := range []string{state.manager.dataDir, filepath.Join(state.manager.stateDir, interruptedVolumeName), filepath.Join(state.manager.mountDir, interruptedVolumeName)} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	for path, body := range map[string]string{
		state.dataFile: "",
		attached:       "",
		filepath.Join(state.manager.stateDir, interruptedVolumeName, lease): "",
		filepath.Join(root, "losetup"):                                      "#!/bin/sh\n[ -e " + attached + " ] && printf '/dev/loop7\\n'; exit 0\n",
		filepath.Join(root, "findmnt"):                                      "#!/bin/sh\nexit 1\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", root)
	backing, err := fileIdentityOf(state.dataFile)
	if err != nil {
		t.Fatal(err)
	}
	exists := func(name string) bool { _, err := os.Stat(filepath.Join(root, name)); return err == nil }
	openLoopDevice = func(string) (loopDevice, error) {
		if state.detachErr != nil {
			return nil, state.detachErr
		}
		claimed := (exists("mounted") && !exists("foreign")) || exists("other-namespace")
		return fakeLoopDevice{backing: backing, claimed: claimed, claimErr: state.claimErr,
			detached: new(bool), closed: new(bool), onDetach: func() {
				state.detaches++
				_ = os.Remove(attached)
			}}, nil
	}
	t.Cleanup(func() { openLoopDevice = openLoopDeviceIoctl })
	return state
}

func (s *interruptedAttach) loopAttached(t *testing.T) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(filepath.Dir(s.manager.dataDir), "attached"))
	return err == nil
}

func TestDeleteKeepsTheImageUntilItsLoopDeviceIsDetached(t *testing.T) {
	// an unlinked image keeps its orphan loop alive, and no later Delete can find it by this path
	state := newInterruptedAttach(t, "container-one")
	if err := os.RemoveAll(filepath.Join(state.manager.stateDir, interruptedVolumeName)); err != nil {
		t.Fatal(err)
	}
	state.detachErr = errors.New("cannot open /dev/loop7")

	err := state.manager.Delete(context.New(), interruptedVolumeName)

	if err == nil {
		t.Fatal("Delete succeeded although the loop device could not be detached")
	}
	if _, statErr := os.Stat(state.dataFile); statErr != nil {
		t.Fatalf("Delete removed the image while its loop device is attached: %v", statErr)
	}
	state.detachErr = nil

	if err := state.manager.Delete(context.New(), interruptedVolumeName); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if _, statErr := os.Stat(state.dataFile); !os.IsNotExist(statErr) {
		t.Fatalf("retry left the image: %v", statErr)
	}
	if state.loopAttached(t) || state.detaches != 1 {
		t.Fatalf("retry left the loop device attached (detaches=%d)", state.detaches)
	}
}

func TestMoveLeftoverFilesKeepsTheSourceWhenTheCopyFails(t *testing.T) {
	for name, cp := range map[string]string{
		"half a copy, as on a full disk":      "/bin/mkdir \"$3\"\nexit 1",
		"a success that left nothing on disk": "exit 0",
	} {
		t.Run(name, func(t *testing.T) { keepsTheSourceWhenTheCopyFails(t, cp) })
	}
}

func keepsTheSourceWhenTheCopyFails(t *testing.T, cp string) {
	root := t.TempDir()
	m := Manager{dataDir: filepath.Join(root, "data")}
	source := filepath.Join(root, "source")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "keep"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "cp"), []byte("#!/bin/sh\n"+cp+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root)

	if _, err := m.moveLeftoverFiles(context.New(), interruptedVolumeName, source); err == nil {
		t.Fatal("a failed copy was reported as a success")
	}

	if _, err := os.Stat(filepath.Join(source, "keep")); err != nil {
		t.Fatalf("the source is gone after a failed copy: %v", err)
	}
	if copies, _ := filepath.Glob(filepath.Join(m.dataDir, ".leftover", interruptedVolumeName, "*")); len(copies) != 0 {
		t.Fatalf("half a copy was left: %v", copies)
	}
}

func TestUnMountReclaimsAnInterruptedAttachAndRetriesAsANoOp(t *testing.T) {
	state := newInterruptedAttach(t, "container-one")
	mountPoint := filepath.Join(state.manager.mountDir, interruptedVolumeName)

	if err := state.manager.UnMount(context.New(), interruptedVolumeName, "container-one"); err != nil {
		t.Fatalf("UnMount after the interrupted attach failed: %v", err)
	}

	if state.loopAttached(t) || state.detaches != 1 {
		t.Fatalf("the orphan loop device is still attached (detaches=%d)", state.detaches)
	}
	if _, err := os.Stat(mountPoint); !os.IsNotExist(err) {
		t.Fatalf("the empty mount-point dir was left: %v", err)
	}
	if _, err := os.Stat(filepath.Join(state.manager.stateDir, interruptedVolumeName)); !os.IsNotExist(err) {
		t.Fatalf("the state dir was left: %v", err)
	}

	// Docker retries the Unmount it saw fail: no lease, no loop, no mount dir -> nothing to do
	if err := state.manager.UnMount(context.New(), interruptedVolumeName, "container-one"); err != nil {
		t.Fatalf("UnMount retry failed: %v", err)
	}
	if state.detaches != 1 {
		t.Fatalf("the retry detached again (detaches=%d)", state.detaches)
	}
}

func TestUnMountKeepsTheFilesOfAnUnmountedMountDir(t *testing.T) {
	// files in a dir that is not a kernel mount are not this volume's: they are kept
	state := newInterruptedAttach(t, "container-one")
	if err := os.Symlink("/bin/cp", filepath.Join(filepath.Dir(state.manager.dataDir), "cp")); err != nil {
		t.Fatal(err)
	}
	mountPoint := filepath.Join(state.manager.mountDir, interruptedVolumeName)
	if err := os.WriteFile(filepath.Join(mountPoint, "not-ours"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}

	err := state.manager.UnMount(context.New(), interruptedVolumeName, "container-one")

	if err != nil {
		t.Fatalf("files in the mount-point dir kept the volume in use: %v", err)
	}
	kept, _ := filepath.Glob(filepath.Join(state.manager.dataDir, ".leftover", interruptedVolumeName, "*", "not-ours"))
	if len(kept) != 1 {
		t.Fatalf("the foreign file was not kept once: %v", kept)
	}
	if _, statErr := os.Stat(filepath.Join(state.manager.stateDir, interruptedVolumeName)); !os.IsNotExist(statErr) {
		t.Fatalf("the lease was left: %v", statErr)
	}
	if state.detaches != 1 {
		t.Fatalf("the orphan loop was not detached first (detaches=%d)", state.detaches)
	}
}

// mountedFinalLease is a volume Docker mounted for one container: the fake findmnt reports the
// mount point while the "mounted" marker exists (on the volume's /dev/loop7, or on a foreign
// /dev/loop8 while "foreign" exists) and fails while "findmnt-broken" exists; the fake umount
// fails while "umount-broken" exists and otherwise drops the marker.
func mountedFinalLease(t *testing.T) (state *interruptedAttach, root string) {
	t.Helper()
	state = newInterruptedAttach(t, "container-one")
	root = filepath.Dir(state.manager.dataDir)
	mountPoint := filepath.Join(state.manager.mountDir, interruptedVolumeName)
	for path, body := range map[string]string{
		filepath.Join(root, "mounted"): "",
		filepath.Join(root, "findmnt"): "#!/bin/sh\n[ -e " + root + "/findmnt-broken ] && { echo 'findmnt: cannot read mountinfo' >&2; exit 2; }\n" +
			"case \"$*\" in *--mountpoint*) [ -e " + root + "/mounted ] && { case \"$*\" in *SOURCE*) [ -e " + root + "/foreign ] && echo /dev/loop8 || echo /dev/loop7 ;; *) echo " + mountPoint + " ;; esac; exit 0; } ;; esac\nexit 1\n",
		filepath.Join(root, "umount"): "#!/bin/sh\n[ -e " + root + "/umount-broken ] && { echo 'umount: target is busy' >&2; exit 32; }\n/bin/rm -f " + root + "/mounted\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	return state, root
}

func TestUnMountKeepsTheFinalLeaseWhenTheMountInspectionFails(t *testing.T) {
	state, root := mountedFinalLease(t)
	if err := os.WriteFile(filepath.Join(root, "findmnt-broken"), nil, 0600); err != nil {
		t.Fatal(err)
	}

	if err := state.manager.UnMount(context.New(), interruptedVolumeName, "container-one"); err == nil {
		t.Fatal("UnMount succeeded although findmnt failed")
	}
	if _, err := os.Stat(filepath.Join(state.manager.stateDir, interruptedVolumeName, "container-one")); err != nil {
		t.Fatalf("the final lease is gone after a failed inspection: %v", err)
	}
	if err := os.Remove(filepath.Join(root, "findmnt-broken")); err != nil {
		t.Fatal(err)
	}

	if err := state.manager.UnMount(context.New(), interruptedVolumeName, "container-one"); err != nil {
		t.Fatalf("the retry failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "mounted")); !os.IsNotExist(err) {
		t.Fatalf("the retry left the volume mounted: %v", err)
	}
}

func TestUnMountKeepsTheFinalLeaseWhenUmountFails(t *testing.T) {
	state, root := mountedFinalLease(t)
	if err := os.WriteFile(filepath.Join(root, "umount-broken"), nil, 0600); err != nil {
		t.Fatal(err)
	}

	if err := state.manager.UnMount(context.New(), interruptedVolumeName, "container-one"); err == nil {
		t.Fatal("UnMount succeeded although umount failed")
	}
	if _, err := os.Stat(filepath.Join(state.manager.stateDir, interruptedVolumeName, "container-one")); err != nil {
		t.Fatalf("the final lease is gone after a failed umount: %v", err)
	}
	if err := os.Remove(filepath.Join(root, "umount-broken")); err != nil {
		t.Fatal(err)
	}

	if err := state.manager.UnMount(context.New(), interruptedVolumeName, "container-one"); err != nil {
		t.Fatalf("the retry failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "mounted")); !os.IsNotExist(err) {
		t.Fatalf("the retry left the volume mounted: %v", err)
	}
}

func TestUnMountDropsANonFinalLeaseWithoutInspectingTheMount(t *testing.T) {
	state, root := mountedFinalLease(t)
	if err := os.WriteFile(filepath.Join(state.manager.stateDir, interruptedVolumeName, "container-two"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "findmnt-broken"), nil, 0600); err != nil {
		t.Fatal(err)
	}

	if err := state.manager.UnMount(context.New(), interruptedVolumeName, "container-one"); err != nil {
		t.Fatalf("UnMount of a non-final lease failed: %v", err)
	}

	if _, err := os.Stat(filepath.Join(state.manager.stateDir, interruptedVolumeName, "container-one")); !os.IsNotExist(err) {
		t.Fatalf("the non-final lease was kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "mounted")); err != nil {
		t.Fatalf("the volume was un-mounted under another lease: %v", err)
	}
}

func TestUnMountLeavesAForeignFilesystemAtTheMountPointAndKeepsTheLease(t *testing.T) {
	// what sits at the mount point must be this volume's own loop: Mount refuses to hand out
	// someone else's filesystem, and a lease that outlived the volume's mount must not tear it down
	state, root := mountedFinalLease(t)
	if err := os.WriteFile(filepath.Join(root, "foreign"), nil, 0600); err != nil {
		t.Fatal(err)
	}

	err := state.manager.UnMount(context.New(), interruptedVolumeName, "container-one")

	if err == nil || !strings.Contains(err.Error(), "not this volume's") {
		t.Fatalf("UnMount accepted a foreign filesystem at the mount point: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "mounted")); statErr != nil {
		t.Fatalf("the foreign filesystem was un-mounted: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(state.manager.stateDir, interruptedVolumeName, "container-one")); statErr != nil {
		t.Fatalf("the lease is gone: %v", statErr)
	}

	// once the foreign mount is gone, the retry cleans up like any lease without a kernel mount
	for _, marker := range []string{"foreign", "mounted"} {
		if err := os.Remove(filepath.Join(root, marker)); err != nil {
			t.Fatal(err)
		}
	}
	if err := state.manager.UnMount(context.New(), interruptedVolumeName, "container-one"); err != nil {
		t.Fatalf("the retry failed: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(state.manager.stateDir, interruptedVolumeName)); !os.IsNotExist(statErr) {
		t.Fatalf("the retry left the state dir: %v", statErr)
	}
}

func TestDeleteRefusesAVolumeWhoseFinalLeaseIsKept(t *testing.T) {
	state, root := mountedFinalLease(t)
	if err := os.WriteFile(filepath.Join(root, "umount-broken"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := state.manager.UnMount(context.New(), interruptedVolumeName, "container-one"); err == nil {
		t.Fatal("UnMount succeeded although umount failed")
	}

	err := state.manager.Delete(context.New(), interruptedVolumeName)

	if err == nil || !strings.Contains(err.Error(), "still in use") {
		t.Fatalf("Delete of a volume that is still mounted returned %v", err)
	}
	if _, statErr := os.Stat(state.dataFile); statErr != nil {
		t.Fatalf("Delete removed the image of a mounted volume: %v", statErr)
	}
	if err := os.Remove(filepath.Join(root, "umount-broken")); err != nil {
		t.Fatal(err)
	}
	if err := state.manager.UnMount(context.New(), interruptedVolumeName, "container-one"); err != nil {
		t.Fatalf("the UnMount retry failed: %v", err)
	}

	if err := state.manager.Delete(context.New(), interruptedVolumeName); err != nil {
		t.Fatalf("Delete after the UnMount failed: %v", err)
	}
	if _, statErr := os.Stat(state.dataFile); !os.IsNotExist(statErr) {
		t.Fatalf("Delete after the UnMount left the image: %v", statErr)
	}
}

func TestDeleteDropsALeaseNoKernelMountBacks(t *testing.T) {
	// a plugin disable drops the propagated mount with no UnMount: the lease stays, the kernel mount
	// does not, and Delete used to refuse the volume as in use for good (DAH-7390)
	state := newInterruptedAttach(t, "container-one")

	if err := state.manager.Delete(context.New(), interruptedVolumeName); err != nil {
		t.Fatalf("Delete of a volume with only a stale lease failed: %v", err)
	}

	if _, err := os.Stat(state.dataFile); !os.IsNotExist(err) {
		t.Fatalf("Delete left the image: %v", err)
	}
	if _, err := os.Stat(filepath.Join(state.manager.stateDir, interruptedVolumeName)); !os.IsNotExist(err) {
		t.Fatalf("Delete left the stale lease: %v", err)
	}
	if _, err := os.Stat(filepath.Join(state.manager.mountDir, interruptedVolumeName)); !os.IsNotExist(err) {
		t.Fatalf("Delete left the empty mount-point dir: %v", err)
	}
	if state.loopAttached(t) {
		t.Fatal("Delete left the loop device attached")
	}
}

func TestDeleteKeepsAVolumeMountedOnlyInAnotherMountNamespace(t *testing.T) {
	// a bind of the volume in another mount namespace: nothing at the mount point in the plugin's
	// own mount table, but the kernel still holds the loop device for that mount
	state := newInterruptedAttach(t, "container-one")
	marker := filepath.Join(filepath.Dir(state.manager.dataDir), "other-namespace")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}

	err := state.manager.Delete(context.New(), interruptedVolumeName)

	if err == nil || !strings.Contains(err.Error(), "still in use") {
		t.Fatalf("Delete of a volume mounted in another namespace returned %v", err)
	}
	if _, statErr := os.Stat(state.dataFile); statErr != nil {
		t.Fatalf("Delete removed the image of a mounted volume: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(state.manager.stateDir, interruptedVolumeName, "container-one")); statErr != nil {
		t.Fatalf("Delete dropped the lease of a mounted volume: %v", statErr)
	}
	if !state.loopAttached(t) {
		t.Fatal("Delete detached the loop device of a mounted volume")
	}

	// once that mount is gone, the stale lease goes like any other
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := state.manager.Delete(context.New(), interruptedVolumeName); err != nil {
		t.Fatalf("Delete after the other mount went failed: %v", err)
	}
	if _, statErr := os.Stat(state.dataFile); !os.IsNotExist(statErr) {
		t.Fatalf("Delete left the image: %v", statErr)
	}
}

func TestDeleteKeepsTheVolumeWhenTheMountClaimCannotBeRead(t *testing.T) {
	// fail closed: a device whose mount state cannot be read is treated as mounted
	state := newInterruptedAttach(t, "container-one")
	state.claimErr = errors.New("cannot open /dev/loop7 exclusively")

	if err := state.manager.Delete(context.New(), interruptedVolumeName); err == nil {
		t.Fatal("Delete succeeded although it could not tell whether the loop device is mounted")
	}
	if _, statErr := os.Stat(state.dataFile); statErr != nil {
		t.Fatalf("Delete removed the image: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(state.manager.stateDir, interruptedVolumeName, "container-one")); statErr != nil {
		t.Fatalf("Delete dropped the lease: %v", statErr)
	}
}
