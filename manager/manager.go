package manager

import (
	"fmt"
	"github.com/ashald/docker-volume-loopback/context"
	"github.com/pkg/errors"
	"io/ioutil"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

var (
	NamePattern = `^[a-zA-Z0-9][\w\-]{1,250}$`
	NameRegex   = regexp.MustCompile(NamePattern)

	MkFsOptions = map[string][]string{
		// under 512 MB mkfs.ext4 picks 1024-byte blocks, which the 4096-byte-sector loop below refuses
		"ext4": {"-F", "-b", "4096"},
		// the feature set xfsprogs 4.19 (the 2019 image) made, so every kernel that mounts
		// those volumes mounts these: newer mkfs defaults need up to kernel 6.10
		"xfs": {"-f", "-m", "reflink=0,rmapbt=0,bigtime=0,inobtcount=0",
			"-i", "nrext64=0,exchange=0", "-n", "parent=0",
			// the loop device below has 4096-byte sectors; xfs refuses a 512-byte-sector image on it
			"-s", "size=4096"},
	}

	// Direct I/O bypasses the host page cache for the image file: the volume's unwritten data lives
	// only in the volume's own filesystem and disappears when its files are unlinked, instead of being
	// flushed to disk by every overlay unmount on the host. 4096-byte sectors align with any backing
	// filesystem; without them direct I/O is EINVAL on hosts with 4K-sector disks. --nooverlap
	// returns the loop device an image already has, as the implicit loop of `mount` did: a second
	// Mount that does not see the first kernel mount (a restarted plugin) then shares one superblock
	// instead of putting a second filesystem instance on the same image.
	LoopOptions = []string{"--direct-io=on", "--sector-size", "4096", "--nooverlap"}
	// the --sector-size above: a data file is sized in whole sectors, since the loop device drops a
	// partial last sector and the read error there makes blkid blind to the filesystem
	LoopSectorSize = int64(4096)
	// a function so a test can stand in for sysfs: forcing a real loop without direct I/O needs a
	// backing filesystem that refuses O_DIRECT
	readLoopDirectIO = func(loopDevice string) (string, error) {
		dio, err := ioutil.ReadFile("/sys/block/" + filepath.Base(loopDevice) + "/loop/dio")
		return strings.TrimSpace(string(dio)), err
	}

	MountOptions = map[string][]string{
		"ext4": {},
		"xfs":  {"-o", "nouuid"},
	}
)

type Manager struct {
	stateDir string
	dataDir  string
	mountDir string
}

type Config struct {
	StateDir string
	DataDir  string
	MountDir string
}

func New(ctx *context.Context, cfg Config) (manager Manager, err error) {
	ctx = ctx.Field(":func", "manager/New")
	{
		initial := ctx.Copy() // we need a copy to avoid late binding and "junk" in fields in defer

		initial.
			Level(context.Debug).
			Field(":param/cfg", cfg).
			Message("invoked")

		defer func() {
			if err != nil {
				initial.
					Level(context.Error).
					Field(":return/err", err).
					Message("failed with an error while instantiating volume manager")
				return
			} else {
				initial.
					Level(context.Info).
					Message("instantiated volume manager")
				initial.
					Level(context.Debug).
					Field(":return/manager", manager).
					Message("finished processing")
			}
		}()
	}

	// state dir
	ctx.
		Level(context.Trace).
		Field("StateDir", cfg.StateDir).
		Message("validating 'StateDir' config field")
	if cfg.StateDir == "" {
		err = errors.Errorf("StateDir is not specified.")
		return
	}

	if !filepath.IsAbs(cfg.StateDir) {
		err = errors.Errorf("StateDir (%s) must be an absolute path", cfg.StateDir)
		return
	}
	manager.stateDir = cfg.StateDir

	// data dir
	ctx.
		Level(context.Trace).
		Field("DataDir", cfg.DataDir).
		Message("validating 'DataDir' config field")
	if cfg.DataDir == "" {
		err = errors.Errorf("DataDir is not specified.")
		return
	}

	if !filepath.IsAbs(cfg.DataDir) {
		err = errors.Errorf("DataDir (%s) must be an absolute path", cfg.DataDir)
		return
	}
	manager.dataDir = cfg.DataDir

	// mount dir
	ctx.
		Level(context.Trace).
		Field("MountDir", cfg.MountDir).
		Message("validating 'MountDir' config field")
	if cfg.MountDir == "" {
		err = errors.Errorf("MountDir is not specified.")
		return
	}

	if !filepath.IsAbs(cfg.MountDir) {
		err = errors.Errorf("MountDir (%s) must be an absolute path", cfg.MountDir)
		return
	}
	manager.mountDir = cfg.MountDir

	return
}

// moveLeftoverFiles moves a mount-point dir to <data dir>/.leftover/<volume>/<time>: Docker deletes the
// plugin's own storage, where the mount points are, when the plugin is removed. A volume name cannot
// start with a dot. That is another filesystem, so it copies, and the source goes only after the copy is
// on disk.
func (m Manager) moveLeftoverFiles(ctx *context.Context, name, source string) (movedTo string, err error) {
	if err = refuseNestedMounts(source); err != nil {
		return
	}
	parent := filepath.Join(m.dataDir, ".leftover", name)
	if err = os.MkdirAll(parent, 0700); err != nil {
		return
	}
	movedTo = filepath.Join(parent, fmt.Sprint(time.Now().UnixNano()))
	output, err := runCommand(ctx, "cp", "-a", source, movedTo)
	if err == nil {
		err = syncTree(movedTo, parent, filepath.Dir(parent), m.dataDir)
	}
	if err == nil {
		// again: the copy can take minutes
		err = refuseNestedMounts(source)
	}
	if err != nil {
		// a retry copies again: half a copy must not fill the disk
		_ = os.RemoveAll(movedTo)
		err = errors.Wrapf(err, "cannot copy the files of '%s' to '%s': %s", source, movedTo, output)
		return
	}
	err = os.RemoveAll(source)
	return
}

func (m Manager) List(ctx *context.Context) (volumes []string, err error) {
	// tracing
	ctx = ctx.
		Field(":func", "manager/List")
	{
		initial := ctx.Copy() // we need a copy to avoid late binding and "junk" in fields in defer

		initial.
			Level(context.Debug).
			Message("invoked")

		defer func() {
			if err != nil {
				initial.
					Level(context.Error).
					Field(":return/error", err).
					Message("failed with an error")
				return
			} else {
				initial.
					Level(context.Debug).
					Field(":return/volumes", volumes).
					Message("finished")
			}
		}()
	}

	// read data dir
	var files []os.FileInfo
	{
		ctx.
			Level(context.Trace).
			Field("data-dir", m.dataDir).
			Message("checking if data-dir exists")

		_, err = os.Stat(m.dataDir)
		if err != nil {
			if os.IsNotExist(err) {
				err = nil
				ctx.
					Level(context.Debug).
					Message("data-dir does not exist - no volumes to report")
				return
			}
			err = errors.Wrapf(err, "couldn't access data dir '%s'", m.dataDir)
			return
		}

		ctx.
			Level(context.Trace).
			Message("reading data-dir")
		files, err = ioutil.ReadDir(m.dataDir)
		if err != nil {
			err = errors.Wrapf(err, "couldn't list files/directories from data dir '%s'", m.dataDir)
		}
	}

	for _, file := range files {
		ctx := ctx.
			Field("entry", file.Name())

		ctx.
			Level(context.Trace).
			Message("processing entry")

		if file.Mode().IsRegular() {
			volumes = append(volumes, file.Name())

			ctx.
				Level(context.Trace).
				Message("including as a volume")
		} else {
			ctx.
				Level(context.Trace).
				Message("skipping entry because it doesn't seem to be a a regular file")
		}
	}

	return
}

func (m Manager) Get(ctx *context.Context, name string) (volume Volume, err error) {
	// tracing
	ctx = ctx.
		Field(":func", "manager/Get")
	{
		initial := ctx.Copy() // we need a copy to avoid late binding and "junk" in fields in defer

		initial.
			Level(context.Debug).
			Field(":param/name", name).
			Message("invoked")

		defer func() {
			if err != nil {
				initial.
					Level(context.Error).
					Field(":return/err", err).
					Message("failed with an error")
				return
			} else {
				initial.
					Level(context.Debug).
					Field(":return/volume", volume).
					Message("finished")
			}
		}()
	}

	// validation
	{
		ctx.
			Level(context.Trace).
			Message("validating name")
		err = validateName(ctx.Derived(), name)
		if err != nil {
			return
		}
	}

	// retrieval
	{
		ctx.
			Level(context.Trace).
			Message("retrieving volume")
		volume, err = m.getVolume(ctx.Derived(), name)
	}

	return
}

func (m Manager) Create(ctx *context.Context, name string, sizeInBytes int64, sparse bool, fs string, uid, gid int, mode uint32) (err error) {
	// tracing
	ctx = ctx.
		Field(":func", "manager/Create")
	{
		initial := ctx.Copy() // we need a copy to avoid late binding and "junk" in fields in defer

		initial.
			Level(context.Debug).
			Field(":param/name", name).
			Field(":param/sizeInBytes", sizeInBytes).
			Field(":param/sparse", sparse).
			Field(":param/fs", fs).
			Field(":param/uid", uid).
			Field(":param/gid", gid).
			Field(":param/mode", fmt.Sprintf("%#o", mode)).
			Message("invoked")

		defer func() {
			if err != nil {
				initial.
					Level(context.Error).
					Field(":return/err", err).
					Message("failed with an error")
				return
			} else {
				initial.
					Level(context.Debug).
					Message("finished")
			}
		}()
	}

	// validation
	var mkfsFlags []string
	{
		ctx.
			Level(context.Trace).
			Field("name", name).
			Message("validating name")
		err = validateName(ctx.Derived(), name)
		if err != nil {
			return
		}

		minSize := int64(20e6)
		ctx.
			Level(context.Trace).
			Field("sizeInBytes", sizeInBytes).
			Field("min-size", minSize).
			Message("validating size to be below min-size")
		if sizeInBytes < minSize {
			return errors.Errorf(
				"requested size '%d' is smaller than minimum allowed 20MB", sizeInBytes)
		}
		sizeInBytes = (sizeInBytes + LoopSectorSize - 1) / LoopSectorSize * LoopSectorSize

		// We perform fs validation and construct mkfs flags array on the way
		ctx.
			Level(context.Trace).
			Field("fs", fs).
			Message("validating fs type to be ext4 or xfs")
		var ok bool
		mkfsFlags, ok = MkFsOptions[fs]
		if !ok {
			err = errors.Errorf("only xfs and ext4 filesystems are supported, '%s' requested", fs)
			return
		}
	}

	// data dir
	{
		var dataDirMode os.FileMode = 0755
		ctx.
			Level(context.Trace).
			Field("datta-dir", m.dataDir).
			Field("mode", fmt.Sprintf("%#o", dataDirMode)).
			Message("ensuring data-dir exists and creating it with proper mode if not")
		err = os.MkdirAll(m.dataDir, dataDirMode)
		if err != nil {
			err = errors.Wrapf(err, "cannot create data dir: '%s'", m.dataDir)
			return
		}
	}

	// create data file
	var dataFilePath = filepath.Join(m.dataDir, name)
	{
		ctx := ctx.
			Field("data-file", dataFilePath).
			Field("sparse", sparse)

		if sparse {
			ctx.
				Level(context.Trace).
				Message("attempting creation of a sparse data-file with 'truncate' exec")
			var errStr string
			errStr, err = runCommand(ctx.Derived(), "truncate", "-s", fmt.Sprint(sizeInBytes), dataFilePath)
			if err != nil {
				ctx.
					Level(context.Trace).
					Message("attempting to cleanup data-file")
				_ = os.Remove(dataFilePath) // attempt to cleanup
				err = errors.Wrapf(err, "error creating sparse data file: %s", errStr)
				return
			}
		} else {
			ctx.
				Level(context.Trace).
				Message("attempting creation of a regular data-file with 'fallocate' exec")
			// Try using fallocate - super fast if data dir is on ext4 or xfs
			var errStr string
			errStr, err = runCommand(ctx.Derived(),
				"fallocate", "-l", fmt.Sprint(sizeInBytes), dataFilePath)

			// fallocate failed - either not enough space or unsupported FS
			if err != nil {
				// If there is not enough space then we just error out
				if strings.Contains(errStr, "No space") {
					ctx.
						Level(context.Trace).
						Message("attempting to cleanup data-file")
					_ = os.Remove(dataFilePath) // Primitive attempt to cleanup
					err = errors.Wrapf(err, "not enough disk space: '%s'", errStr)
					return
				}

				ctx.
					Level(context.Warning).
					Message("it seems that 'fallocate' is not supported - falling back to 'dd' to create data-file")

				// Here we assume that FS is unsupported and will fall back to 'dd' which is slow but should work everywhere
				of := "of=" + dataFilePath
				bs := int64(1 << 20)
				count := sizeInBytes / bs // the tail below one block is written in sectors after this dd
				ctx.
					Level(context.Trace).
					Message("attempting creation of a regular data-file with 'dd' exec")
				errStr, err = runCommand(ctx.Derived(),
					"dd",
					"if=/dev/zero", of, fmt.Sprintf("bs=%d", bs), fmt.Sprintf("count=%d", count),
				)

				// Something went wrong - likely no space on an fallocate-incompatible FS
				if err != nil {
					ctx.
						Level(context.Trace).
						Message("attempting to cleanup data-file")
					_ = os.Remove(dataFilePath) // Primitive attempt to cleanup
					err = errors.Wrapf(err, errStr)
					return
				}

				// the tail below one block, written rather than truncated into place: a regular (sparse=false)
				// volume reserves all of its rounded size (see LoopSectorSize)
				if tail := sizeInBytes - count*bs; tail > 0 {
					errStr, err = runCommand(ctx.Derived(),
						"dd", "if=/dev/zero", of, fmt.Sprintf("bs=%d", LoopSectorSize),
						fmt.Sprintf("count=%d", tail/LoopSectorSize),
						fmt.Sprintf("seek=%d", count*bs/LoopSectorSize), "conv=notrunc",
					)
					if err != nil {
						_ = os.Remove(dataFilePath)
						err = errors.Wrapf(err, "cannot write the data-file's last sectors: %s", errStr)
						return
					}
				}
			}
		}
		defer func() {
			if err != nil {
				ctx.
					Level(context.Trace).
					Message("attempting to cleanup data-file")
				_ = os.Remove(dataFilePath)
			}
		}()
	}

	// format data file
	{
		ctx.
			Level(context.Trace).
			Field("fs", fs).
			Field("data-file", dataFilePath).
			Message("attempting to create fs within data-file")

		var errStr string
		errStr, err = runCommand(ctx.Derived(), "mkfs."+fs, append(mkfsFlags, dataFilePath)...)
		if err != nil {
			err = errors.Wrapf(err, "cannot format datafile as '%s' filesystem: %s", fs, errStr)
			return
		}
	}

	// At this point we're done - last step is to adjust ownership and mode if required.
	ctx.
		Level(context.Debug).
		Message("initial volume creation complete")

	if uid >= 0 || gid >= 0 || mode > 0 {
		lease := "driver"
		ctx := ctx.Field("lease", lease)

		// mount volume to adjust its credentials
		var mountPath string
		{
			ctx.
				Level(context.Trace).
				Message("mounting volume adjust credentials using fake lease")

			mountPath, err = m.Mount(ctx.Derived(), name, lease)
			if err != nil {
				err = errors.Wrapf(err, "cannot mount volume to adjust its root owner/permissions")
				return
			}

			defer func() {
				ctx.
					Level(context.Trace).
					Message("un-mounting volume to clean-up")

				err = m.UnMount(ctx.Derived(), name, lease)
			}()
		}

		if mode > 0 {
			ctx.
				Level(context.Trace).
				Field("mode", fmt.Sprintf("%#o", mode)).
				Message("adjusting volume's root mode with 'chmod' exec")

			var errStr string
			errStr, err = runCommand(ctx.Derived(), "chmod", fmt.Sprintf("%#o", mode), mountPath)
			if err != nil {

				_ = m.UnMount(ctx.Derived(), name, lease)
				err = errors.Wrapf(err, "cannot adjust volume root permissions: %s", errStr)
				return
			}
		}

		if uid >= 0 || gid >= 0 {
			ctx.
				Level(context.Trace).
				Field("uid", uid).
				Field("gid", gid).
				Message("adjusting volume's root uid/gid with 'chown' syscall")

			err = os.Chown(mountPath, uid, gid)
			if err != nil {
				err = errors.Wrapf(err, "cannot adjust volume root owner")
				return
			}
		}
	}

	return
}

func (m Manager) Mount(ctx *context.Context, name string, lease string) (result string, err error) {
	// tracing
	ctx = ctx.
		Field(":func", "manager/Mount")
	{
		initial := ctx.Copy() // we need a copy to avoid late binding and "junk" in fields in defer

		initial.
			Level(context.Debug).
			Field(":param/name", name).
			Field(":param/lease", lease).
			Message("invoked")

		defer func() {
			if err != nil {
				initial.
					Level(context.Error).
					Field(":return/err", err).
					Message("failed with an error")
				return
			} else {
				initial.
					Level(context.Debug).
					Field(":return/result", result).
					Message("finished")
			}
		}()
	}

	// validate name
	{
		ctx.
			Level(context.Trace).
			Message("validating name")
		err = validateName(ctx.Derived(), name)
		if err != nil {
			return
		}
	}

	// get metadata
	var volume Volume
	{
		ctx.
			Level(context.Trace).
			Message("retrieving metadata")
		volume, err = m.getVolume(ctx.Derived(), name)
		if err != nil {
			err = errors.Wrap(err, "cannot get volume metadata")
			return
		}
	}

	// check other usage
	var isAlreadyMounted bool
	{
		ctx.
			Level(context.Trace).
			Message("checking if volume is mounted anywhere else")
		// Lease files can survive a plugin restart after the kernel mount is lost.
		isAlreadyMounted, err = isMountPoint(volume.MountPointPath)
		if err != nil {
			err = errors.Wrap(err, "cannot check volume mount status")
			return
		}
		if isAlreadyMounted {
			// only this volume's own filesystem is handed out and torn down from here
			var mountBelongsToVolume bool
			mountBelongsToVolume, err = mountBelongsToDataFile(volume.MountPointPath, volume.DataFilePath)
			if err != nil {
				err = errors.Wrap(err, "cannot check what is mounted at the volume mount point")
				return
			}
			if !mountBelongsToVolume {
				err = errors.Errorf("mount point '%s' holds a filesystem that is not this volume's",
					volume.MountPointPath)
				return
			}
		}
	}

	// ensure state dir exists
	{
		ctx := ctx.
			Field("sttate-dir", volume.StateDir)

		ctx.
			Level(context.Trace).
			Message("checking if state-dir exists")
		_, err = os.Stat(volume.StateDir)

		if err != nil {
			if os.IsNotExist(err) {
				var stateDirMode os.FileMode = 0755
				ctx.
					Level(context.Trace).
					Field("stateDirMode", stateDirMode).
					Message("creating state-dir")
				err = os.MkdirAll(volume.StateDir, stateDirMode)
				if err != nil {
					err = errors.Wrap(err, "cannot create volume state dir")
					return
				}
				defer func() {
					if err != nil && !isAlreadyMounted {
						ctx.
							Level(context.Trace).
							Message("attempting to cleanup state-dir")
						_ = os.Remove(volume.StateDir)
					}
				}()
			}
		}
	}

	// record lease
	var leaseFile string
	{
		leaseFile = filepath.Join(volume.StateDir, lease)

		ctx := ctx.
			Field("lease-file", leaseFile)

		ctx.
			Level(context.Trace).
			Message("checking if lease-file exists")
		var leaseStat os.FileInfo
		leaseStat, err = os.Stat(leaseFile)
		if err != nil {
			if !os.IsNotExist(err) {
				err = errors.Wrapf(err, "cannot access lease file '%s'", leaseFile)
				return
			}
		}
		if leaseStat == nil {
			ctx.
				Level(context.Trace).
				Message("creating lease-file")
			var leaseFileHandle *os.File
			leaseFileHandle, err = os.Create(leaseFile)
			if err != nil {
				err = errors.Wrapf(err, "cannot create lease file '%s'", lease)
				return
			}
			defer func() {
				if err != nil {
					ctx.
						Level(context.Trace).
						Message("attempting to cleanup lease-file")
					_ = os.Remove(leaseFile)
				}
			}()
			err = leaseFileHandle.Close()
			if err != nil {
				err = errors.Wrapf(err, "cannot close lease file '%s'", lease)
				return
			}
		}
	}

	// mount
	{
		ctx := ctx.
			Field("mount-point", volume.MountPointPath)

		if isAlreadyMounted {
			ctx.
				Level(context.Trace).
				Message("volume already mounted at internal mount-point")
		} else {
			var mountPointMode os.FileMode = 0777
			ctx.
				Level(context.Trace).
				Field("mode", fmt.Sprintf("%#o", mountPointMode)).
				Message("creating mount-point")

			err = os.Mkdir(volume.MountPointPath, mountPointMode)
			if os.IsExist(err) {
				// An interrupted mount left the directory. Files written into it are not the volume's:
				// they are kept in the data dir, never deleted and never hidden under the mount.
				var mountDirectoryEntries []os.FileInfo
				mountDirectoryEntries, err = ioutil.ReadDir(volume.MountPointPath)
				if err == nil && len(mountDirectoryEntries) != 0 {
					var movedTo string
					movedTo, err = m.moveLeftoverFiles(ctx.Derived(), name, volume.MountPointPath)
					if err == nil {
						ctx.
							Level(context.Warning).
							Field("entries", len(mountDirectoryEntries)).
							Field("moved-to", movedTo).
							Message("the unmounted mount point held files; moved them aside")
						err = os.Mkdir(volume.MountPointPath, mountPointMode)
					}
				}
			}
			if err != nil {
				err = errors.Wrapf(err, "cannot create mount point dir '%s'", volume.MountPointPath)
				return
			}

			ctx.
				Level(context.Trace).
				Message("resolving volume fs to determine mount options")
			var fs string
			fs, err = volume.Fs(ctx.Derived())
			if err != nil {
				_ = os.Remove(volume.MountPointPath)
				err = errors.Wrapf(err, "cannot resolve volume fs to determine mount options")
				return
			}

			// a loop left by a plugin killed before its mount would otherwise be reused by --nooverlap
			ctx.
				Level(context.Trace).
				Message("detaching loop devices of the data file that back no mount")
			if _, strayErr := detachStrayLoops(ctx.Derived(), volume.DataFilePath); strayErr != nil {
				ctx.
					Level(context.Warning).
					Field("error", strayErr).
					Message("cannot detach stray loop devices; mounting anyway")
			}

			ctx.
				Level(context.Trace).
				Field("loop-options", LoopOptions).
				Message("attaching data file to a loop device")
			var losetupOutput, loopDevice string
			losetupOutput, err = runCommandStdout(ctx.Derived(),
				"losetup",
				append(append([]string{}, LoopOptions...), "--find", "--show", volume.DataFilePath)...,
			)
			if err == nil {
				loopDevice, err = loopDeviceFromLosetup(losetupOutput)
			}
			if err != nil {
				ctx.
					Level(context.Trace).
					Message("attempting to cleanup internal mount-point")
				_ = os.Remove(volume.MountPointPath)

				err = errors.Wrapf(err,
					"cannot attach data file '%s' to a loop device",
					volume.DataFilePath)
				return
			}

			// a backing filesystem that refuses O_DIRECT leaves a working buffered loop behind the
			// same command, and a buffered loop brings the host page cache back: the Mount fails
			// rather than hand out a volume this generation makes no promise for
			if dio, readErr := readLoopDirectIO(loopDevice); readErr != nil || dio != "1" {
				ctx.
					Level(context.Trace).
					Message("attempting to cleanup loop device and internal mount-point")
				_, _ = runCommand(ctx.Derived(), "losetup", "-d", loopDevice)
				_ = os.Remove(volume.MountPointPath)

				if readErr != nil {
					err = errors.Wrapf(readErr, "cannot read the direct I/O state of '%s'", loopDevice)
				} else {
					err = errors.Errorf("direct I/O is not in effect on '%s' (dio=%s): the backing filesystem refuses O_DIRECT",
						loopDevice, dio)
				}
				return
			}

			mountFlags := MountOptions[fs]

			ctx.
				Level(context.Trace).
				Field("loop-device", loopDevice).
				Field("mount-flags", mountFlags).
				Message("mounting volume to its internal mount-point")
			var errStr string
			// explicit type: without it mount asks blkid and, when that answers nothing, walks
			// /proc/filesystems, which lacks xfs on a host that never loaded the module
			errStr, err = runCommand(ctx.Derived(),
				"mount",
				append(append([]string{"-t", fs}, mountFlags...), loopDevice, volume.MountPointPath)...,
			)

			if err != nil {
				ctx.
					Level(context.Trace).
					Message("attempting to cleanup loop device and internal mount-point")
				_, _ = runCommand(ctx.Derived(), "losetup", "-d", loopDevice)
				_ = os.Remove(volume.MountPointPath)

				err = errors.Wrapf(err,
					"cannot mount data file '%s' (%s) at '%s': %s",
					volume.DataFilePath, loopDevice, volume.MountPointPath, errStr)
				return
			}

			// Detaching a busy loop device only marks it autoclear: the kernel frees it with the
			// last unmount, as it does for the implicit loop of `mount`, so a mount lost outside
			// UnMount does not leak the device.
			ctx.
				Level(context.Trace).
				Message("marking the loop device autoclear")
			if errStr, autoclearErr := runCommand(ctx.Derived(), "losetup", "-d", loopDevice); autoclearErr != nil {
				// the mount is up and UnMount detaches the device itself (`umount -d`): not a failure
				ctx.
					Level(context.Warning).
					Field("loop-device", loopDevice).
					Field("error", errStr).
					Message("cannot mark the loop device autoclear; UnMount will detach it")
			}
		}
	}

	result = volume.MountPointPath
	return
}

// removeStateDir drops the volume's final lease once no kernel mount is left for it
func removeStateDir(ctx *context.Context, volume Volume) error {
	ctx.
		Level(context.Trace).
		Field("state-dir", volume.StateDir).
		Message("removing volume's state-dir because it is not mounted anywhere else")
	if err := os.RemoveAll(volume.StateDir); err != nil {
		return errors.Wrapf(err, "cannot remove state dir '%s'", volume.StateDir)
	}
	return nil
}

func (m Manager) UnMount(ctx *context.Context, name string, lease string) (err error) {
	// tracing
	ctx = ctx.
		Field(":func", "manager/UnMount")
	{
		initial := ctx.Copy() // we need a copy to avoid late binding and "junk" in fields in defer

		initial.
			Level(context.Debug).
			Field(":param/name", name).
			Field(":param/lease", lease).
			Message("invoked")

		defer func() {
			if err != nil {
				initial.
					Level(context.Error).
					Field(":return/err", err).
					Message("failed with an error")
				return
			} else {
				initial.
					Level(context.Debug).
					Message("finished")
			}
		}()
	}

	// validate name
	{
		ctx.
			Level(context.Trace).
			Message("validating name")
		err = validateName(ctx.Derived(), name)
		if err != nil {
			return
		}
	}

	// get metadata
	var volume Volume
	{
		ctx.
			Level(context.Trace).
			Message("retrieving metadata")
		volume, err = m.getVolume(ctx.Derived(), name)
		if err != nil {
			err = errors.Wrap(err, "cannot get volume metadata")
			return
		}
	}

	// check the lease file
	leaseFile := filepath.Join(volume.StateDir, lease)
	var leaseMissing bool
	{
		ctx.
			Level(context.Trace).
			Field("lease-file", leaseFile).
			Message("checking lease-file")
		_, err = os.Stat(leaseFile)
		// a retry after a Mount interrupted between attach and mount has no lease: it still gets
		// to the cleanup below, never to a kernel mount
		leaseMissing = os.IsNotExist(err)
		if err != nil && !leaseMissing {
			err = errors.Wrapf(err, "cannot stat lease file '%s'", lease)
			return
		}
		err = nil
	}

	// check other usage; only a non-final lease is removed here: the final one stays until the
	// kernel mount is gone, so a failed inspection or umount leaves the lease a retry needs
	var isMountedAnywhereElse bool
	{
		ctx.
			Level(context.Trace).
			Message("checking if volume is mounted anywhere else")
		var leaseFiles []os.FileInfo
		leaseFiles, err = ioutil.ReadDir(volume.StateDir)
		if err != nil && !os.IsNotExist(err) {
			err = errors.Wrap(err, "cannot figure out if volume is used anywhere else")
			return
		}
		err = nil
		for _, leaseFileInfo := range leaseFiles {
			isMountedAnywhereElse = isMountedAnywhereElse || leaseFileInfo.Name() != lease
		}
		if isMountedAnywhereElse {
			ctx.
				Level(context.Trace).
				Field("lease-file", leaseFile).
				Message("removing lease-file")
			err = os.Remove(leaseFile)
			if err != nil && !os.IsNotExist(err) {
				err = errors.Wrapf(err, "cannot remove lease file '%s'", lease)
				return
			}
			err = nil
		}
	}

	// un-mount
	{
		if !isMountedAnywhereElse {
			ctx.
				Level(context.Trace).
				Message("checking if the volume is mounted at its internal mount-point")
			var isMounted bool
			isMounted, err = isMountPoint(volume.MountPointPath)
			if err != nil {
				err = errors.Wrap(err, "cannot check volume mount status")
				return
			}
			if isMounted && leaseMissing {
				// a kernel mount nobody holds a lease for is not this call's to tear down
				err = errors.Errorf("cannot remove lease file '%s': it does not exist", lease)
				return
			}

			if !isMounted {
				// a Mount killed between attach and mount left a loop device and an empty
				// mount-point dir; umount has nothing to do, and a RemoveAll here could eat files
				ctx.
					Level(context.Trace).
					Message("no kernel mount: detaching loop devices of the data file that back no mount")
				_, err = detachStrayLoops(ctx.Derived(), volume.DataFilePath)
				if err != nil {
					err = errors.Wrapf(err, "cannot detach the loop devices of '%s'", volume.DataFilePath)
					return
				}
				err = os.Remove(volume.MountPointPath)
				if os.IsExist(err) { // not empty
					_, err = m.moveLeftoverFiles(ctx.Derived(), name, volume.MountPointPath)
				}
				if err != nil && !os.IsNotExist(err) {
					err = errors.Wrapf(err, "cannot remove mount point dir '%s'", volume.MountPointPath)
					return
				}
				err = removeStateDir(ctx.Derived(), volume)
				return
			}

			// what sits at the mount point must be this volume's own loop: Mount refused to hand
			// out someone else's filesystem, and a lease that outlived the mount must not tear it down
			var mountBelongsToVolume bool
			mountBelongsToVolume, err = mountBelongsToDataFile(volume.MountPointPath, volume.DataFilePath)
			if err != nil {
				err = errors.Wrap(err, "cannot check what is mounted at the volume mount point")
				return
			}
			if !mountBelongsToVolume {
				err = errors.Errorf("mount point '%s' holds a filesystem that is not this volume's",
					volume.MountPointPath)
				return
			}

			ctx.
				Level(context.Trace).
				Message("un-mounting volume from its internal mount-point")
			var errStr string
			errStr, err = runCommand(ctx.Derived(), "umount", "-ld", volume.MountPointPath)

			if err != nil {
				err = errors.Wrapf(err,
					"cannot un-mount data file '%s' from '%s': %s",
					volume.DataFilePath, volume.MountPointPath, errStr)
				return
			}
			err = removeStateDir(ctx.Derived(), volume)
			if err != nil {
				return
			}
			ctx.
				Level(context.Trace).
				Field("mount-point", volume.MountPointPath).
				Message("removing internal mount-point dir")
			err = os.RemoveAll(volume.MountPointPath)
			if err != nil {
				err = errors.Wrapf(err, "cannot remove mount point dir '%s'", volume.MountPointPath)
				return
			}

			ctx.
				Level(context.Trace).
				Message("detaching loop devices of the data file that back no mount")
			if _, strayErr := detachStrayLoops(ctx.Derived(), volume.DataFilePath); strayErr != nil {
				ctx.
					Level(context.Warning).
					Field("error", strayErr).
					Message("cannot detach stray loop devices; the volume is un-mounted")
			}
		}
	}

	return
}

func (m Manager) Delete(ctx *context.Context, name string) (err error) {
	// tracing
	ctx = ctx.
		Field(":func", "manager/Delete")
	{
		initial := ctx.Copy() // we need a copy to avoid late binding and "junk" in fields in defer

		initial.
			Level(context.Debug).
			Field(":param/name", name).
			Message("invoked")

		defer func() {
			if err != nil {
				initial.
					Level(context.Error).
					Field(":return/err", err).
					Message("failed with an error")
				return
			} else {
				initial.
					Level(context.Debug).
					Message("finished")
			}
		}()
	}

	// validate name
	{
		ctx.
			Level(context.Trace).
			Message("validating name")
		err = validateName(ctx.Derived(), name)
		if err != nil {
			return
		}
	}

	// get metadata
	var volume Volume
	{
		ctx.
			Level(context.Trace).
			Message("retrieving metadata")
		volume, err = m.Get(ctx.Derived(), name)
		if err != nil {
			err = errors.Wrap(err, "cannot get volume metadata")
			return
		}
	}

	// is it still mounted?
	{
		ctx.
			Level(context.Trace).
			Message("checking if volume is still mounted")

		var hasLease bool
		hasLease, err = volume.IsMounted(ctx.Derived())

		if err != nil {
			err = errors.Wrap(err, "cannot get volume mount status")
			return
		}
		// the kernel decides, not findmnt here: a bind of the volume in another mount namespace
		// keeps its loop device mounted with nothing to see in the plugin's own mount table, and a
		// loop that backs no mount is what a killed plugin left (an unlinked data file keeps it
		// alive, and no later call could find it by this path). Any doubt keeps the volume.
		ctx.
			Level(context.Trace).
			Message("detaching loop devices of the data file that back no mount")
		var inUse bool
		inUse, err = detachStrayLoops(ctx.Derived(), volume.DataFilePath)
		if err != nil {
			err = errors.Wrapf(err, "cannot detach the loop devices of '%s'", volume.DataFilePath)
			return
		}
		if inUse {
			err = errors.Errorf("volume '%s' still in use", name)
			return
		}

		if hasLease {
			// the kernel decides, not the lease: a plugin disable drops the propagated mount with no
			// UnMount and Docker never retries an UnMount it gave up on, so a lease can outlive its mount
			var isMounted bool
			isMounted, err = isMountPoint(volume.MountPointPath)
			if err != nil {
				err = errors.Wrap(err, "cannot check volume mount status")
				return
			}
			if isMounted {
				// a held lease is the error: Wrap(nil) would return nil and report the delete as done
				err = errors.Errorf("volume '%s' still in use", name)
				return
			}
			ctx.
				Level(context.Warning).
				Field("state-dir", volume.StateDir).
				Message("dropping leases no kernel mount backs")
			// only an empty dir: files written into the bare mount point stay for an operator
			if rmErr := os.Remove(volume.MountPointPath); rmErr != nil && !os.IsNotExist(rmErr) {
				ctx.
					Level(context.Warning).
					Field("error", rmErr).
					Message("cannot remove the mount point dir; deleting the volume anyway")
			}
			err = removeStateDir(ctx.Derived(), volume)
			if err != nil {
				return
			}
		}
	}

	// delete data file
	{
		ctx.
			Level(context.Trace).
			Field("data-file", volume.DataFilePath).
			Message("removing data-file")

		err = os.Remove(volume.DataFilePath)

		if err != nil {
			err = errors.Wrapf(err, "cannot delete '%s'", volume.DataFilePath)
			return
		}
	}

	return
}

func (m Manager) getVolume(ctx *context.Context, name string) (volume Volume, err error) {
	ctx = ctx.
		Field(":func", "manager/getVolume")
	{
		initial := ctx.Copy() // we need a copy to avoid late binding and "junk" in fields in defer
		initial.
			Level(context.Debug).
			Field(":param/name", name).
			Message("invoked")

		defer func() {
			if err != nil {
				initial.
					Level(context.Error).
					Field(":return/err", err).
					Message("failed with an error")
				return
			} else {
				initial.
					Level(context.Debug).
					Field(":return/volume", volume).
					Message("finished")
			}
		}()
	}

	volumeDataFilePath := filepath.Join(m.dataDir, name)
	volumeDataFileInfo, err := os.Stat(volumeDataFilePath)

	if err != nil {
		if os.IsNotExist(err) {
			err = errors.Errorf("volume '%s' does not exist", name)
		}
		return
	}

	if !volumeDataFileInfo.Mode().IsRegular() {
		err = errors.Errorf(
			"volume data path expected to point toa file but it appears to be something else: '%s'",
			volumeDataFilePath)
		return
	}

	details, ok := volumeDataFileInfo.Sys().(*syscall.Stat_t)
	if !ok {
		err = errors.Errorf(
			"an issue occurred while retrieving details about volume '%s' - cannot stat '%s'",
			name, volumeDataFilePath)
	}

	mountPointPath := filepath.Join(m.mountDir, name)

	volume = Volume{
		Name:                 name,
		AllocatedSizeInBytes: uint64(details.Blocks * 512),
		MaxSizeInBytes:       uint64(details.Size),
		StateDir:             filepath.Join(m.stateDir, name),
		DataFilePath:         volumeDataFilePath,
		MountPointPath:       mountPointPath,
		CreatedAt:            volumeDataFileInfo.ModTime(),
	}

	return
}
