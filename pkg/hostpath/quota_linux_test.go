/*
Copyright 2026 The hostpath provisioner Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package hostpath

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/sys/unix"
)

func fakeQuotaControl(t *testing.T, control func(int, uint32, uint32, *diskQuota) error) {
	t.Helper()
	original := quotaControlFD
	quotaControlFD = control
	t.Cleanup(func() { quotaControlFD = original })
}

// Check the kernel record layout so fields cannot silently move on another CPU.
func TestDiskQuotaLayout(t *testing.T) {
	var quota diskQuota
	if unsafe.Sizeof(quota) != 72 || unsafe.Offsetof(quota.Valid) != 64 {
		t.Fatalf("invalid quota layout: size=%d valid offset=%d", unsafe.Sizeof(quota), unsafe.Offsetof(quota.Valid))
	}
}

// Both filesystems use byte usage and 1KiB limits through the common quota API.
// An empty PATH also checks that reading quotas does not launch a quota tool.
func TestProjectQuotaReadsFromDirectory(t *testing.T) {
	for _, fsType := range []string{ext4, xfs} {
		t.Run(fsType, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", "")
			var expected unix.Stat_t
			if err := unix.Stat(dir, &expected); err != nil {
				t.Fatal(err)
			}
			openedFD := -1
			fakeQuotaControl(t, func(fd int, command, id uint32, quota *diskQuota) error {
				var actual unix.Stat_t
				if err := unix.Fstat(fd, &actual); err != nil {
					t.Fatal(err)
				}
				if actual.Mode&unix.S_IFMT != unix.S_IFDIR || actual.Dev != expected.Dev || actual.Ino != expected.Ino {
					t.Fatal("quota operation must use the pool directory, not a block device")
				}
				if command != 0x80000702 || id != 2147483647 {
					t.Fatalf("wrong quota command or project: %#x, %d", command, id)
				}
				openedFD = fd
				quota.CurrentSpace, quota.BlockHardLimit = 2*1024*1024+13, 10240
				return nil
			})
			used, hard, err := queryProjectQuotaBytes(2147483647, dir, fsType)
			if err != nil || used != 2*1024*1024+13 || hard != 10*1024*1024 {
				t.Fatalf("quota bytes=(%d,%d), error=%v", used, hard, err)
			}
			var closed unix.Stat_t
			if err := unix.Fstat(openedFD, &closed); !errors.Is(err, unix.EBADF) {
				t.Fatalf("quota directory descriptor was not closed: %v", err)
			}
		})
	}
}

// Round the hard limit up to a whole quota block without changing usage,
// inode limits or timers in the filesystem's quota record.
func TestProjectQuotaLimitRounding(t *testing.T) {
	for _, tc := range []struct {
		bytes  int64
		blocks uint64
	}{
		{1, 1}, {1024, 1}, {1025, 2}, {10 * 1024 * 1024, 10240},
		{math.MaxInt64 - 1023, uint64(math.MaxInt64 / quotaBlockBytes)},
	} {
		dir := t.TempDir()
		fakeQuotaControl(t, func(_ int, command, id uint32, quota *diskQuota) error {
			if command != 0x80000802 || id != 1001 {
				t.Fatalf("wrong quota command or project: %#x, %d", command, id)
			}
			want := diskQuota{BlockHardLimit: tc.blocks, Valid: 1}
			if *quota != want {
				t.Fatalf("limit for %d bytes=%+v, want %+v", tc.bytes, *quota, want)
			}
			return nil
		})
		if err := setProjectQuotaLimitBytes(dir, 1001, tc.bytes); err != nil {
			t.Fatal(err)
		}
	}
}

// Invalid sizes must fail before making a syscall or changing quota records.
func TestProjectQuotaLimitRejectsInvalidSizes(t *testing.T) {
	fakeQuotaControl(t, func(int, uint32, uint32, *diskQuota) error {
		t.Fatal("invalid quota size reached the kernel")
		return nil
	})
	for _, size := range []int64{-1, 0, math.MaxInt64} {
		if err := setProjectQuotaLimitBytes(t.TempDir(), 1001, size); err == nil {
			t.Fatalf("accepted invalid quota size %d", size)
		}
	}
}

// Cleanup clears limits and timers without overwriting the kernel's usage counters.
func TestClearProjectQuota(t *testing.T) {
	called := false
	fakeQuotaControl(t, func(_ int, command, id uint32, quota *diskQuota) error {
		called = true
		if command != 0x80000802 || id != 1001 || *quota != (diskQuota{Valid: 53}) {
			t.Fatalf("unexpected quota cleanup: command=%#x id=%d record=%+v", command, id, quota)
		}
		return nil
	})
	if err := clearProjectQuota(t.TempDir(), 0); err == nil || called {
		t.Fatal("cleanup must reject the default project before making a syscall")
	}
	if err := clearProjectQuota(t.TempDir(), 1001); err != nil || !called {
		t.Fatalf("cleanup did not clear project limits: %v", err)
	}
}

// A failed quota update leaves an empty directory for retry instead of losing its ID.
func TestDeleteQuotaVolumeRetriesCleanup(t *testing.T) {
	pool := t.TempDir()
	path := filepath.Join(pool, "volume")
	if err := os.MkdirAll(filepath.Join(path, "nested"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "nested", "data"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	attempts := 0
	fakeQuotaControl(t, func(_ int, command, id uint32, quota *diskQuota) error {
		attempts++
		entries, err := os.ReadDir(path)
		if err != nil || len(entries) != 0 {
			t.Fatalf("directory must remain empty until quota cleanup succeeds: %v", err)
		}
		if attempts == 1 {
			return unix.EIO
		}
		return nil
	})
	if err := deleteQuotaVolume(path, pool, 1001); !errors.Is(err, unix.EIO) {
		t.Fatalf("cleanup failure must be returned: %v", err)
	}
	if err := deleteQuotaVolume(path, pool, 1001); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) || attempts != 2 {
		t.Fatalf("retry must clear the quota and remove the directory: attempts=%d error=%v", attempts, err)
	}
}

// Preserve permission, disabled-quota and I/O errors instead of reporting zero usage.
func TestProjectQuotaControlErrors(t *testing.T) {
	for _, cause := range []error{unix.EPERM, unix.ESRCH, unix.EIO, unix.ENOSYS} {
		t.Run(cause.Error(), func(t *testing.T) {
			fakeQuotaControl(t, func(int, uint32, uint32, *diskQuota) error { return cause })
			_, _, err := queryProjectQuotaBytes(1001, t.TempDir(), xfs)
			if !errors.Is(err, cause) || !strings.Contains(err.Error(), "1001") {
				t.Fatalf("lost quota error context: %v", err)
			}
			if errors.Is(cause, unix.ENOSYS) && !strings.Contains(err.Error(), "Linux 5.14") {
				t.Fatalf("missing kernel requirement: %v", err)
			}
			if err := setProjectQuotaLimitBytes(t.TempDir(), 1001, 1024); !errors.Is(err, cause) {
				t.Fatalf("lost quota write error: %v", err)
			}
		})
	}
}

// Do not return a wrapped or negative capacity when the kernel record is too large.
func TestProjectQuotaReadRejectsOverflow(t *testing.T) {
	for _, quota := range []diskQuota{{CurrentSpace: math.MaxUint64}, {BlockHardLimit: math.MaxUint64}} {
		fakeQuotaControl(t, func(_ int, _, _ uint32, result *diskQuota) error { *result = quota; return nil })
		if _, _, err := queryProjectQuotaBytes(1001, t.TempDir(), ext4); err == nil {
			t.Fatal("accepted overflowing quota record")
		}
	}
}

// Missing paths and unsupported filesystems must fail before the quota syscall.
func TestProjectQuotaRejectsInvalidFilesystem(t *testing.T) {
	fakeQuotaControl(t, func(int, uint32, uint32, *diskQuota) error {
		t.Fatal("invalid filesystem reached the quota syscall")
		return nil
	})
	if _, _, err := queryProjectQuotaBytes(1001, filepath.Join(t.TempDir(), "missing"), xfs); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected missing mount error, got %v", err)
	}
	if _, _, err := queryProjectQuotaBytes(1001, t.TempDir(), "nfs"); err == nil {
		t.Fatal("accepted unsupported filesystem")
	}
}

// Run on a disposable quota-enabled filesystem inside a chroot without /dev.
// This checks real kernel reads, hard-limit enforcement and limit updates.
func TestProjectQuotaWithoutDeviceNodes(t *testing.T) {
	pool := os.Getenv("HPP_QUOTA_TEST_PATH")
	if pool == "" {
		t.Skip("set HPP_QUOTA_TEST_PATH to an isolated ext4/XFS mount in a chroot without /dev")
	}
	if _, err := os.Stat("/dev"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("this kernel test must run without /dev: %v", err)
	}
	fsType, err := getFilesystemType(pool)
	if err != nil {
		t.Fatal(err)
	}
	const projectID = 1001
	dir, err := os.MkdirTemp(pool, "quota-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
		if err := projectQuotaControl(pool, quotaSet, projectID, &diskQuota{Valid: quotaBlockLimits}); err != nil {
			t.Errorf("failed to clear test quota: %v", err)
		}
	})
	setLimit := setExt4ProjectQuota
	if fsType == xfs {
		setLimit = setXfsProjectQuota
	}
	if err := setLimit(dir, projectID, 8*1024*1024); err != nil {
		t.Fatal(err)
	}
	write := func(name string, size int) error {
		// The test is privileged, but application writes must not bypass quotas.
		// Capabilities belong to a thread, so keep this write on the same thread.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
		var capabilities [2]unix.CapUserData
		if err := unix.Capget(&header, &capabilities[0]); err != nil {
			return err
		}
		original := capabilities
		capabilities[0].Effective &^= 1 << unix.CAP_SYS_RESOURCE
		if err := unix.Capset(&header, &capabilities[0]); err != nil {
			return err
		}
		defer func() {
			if err := unix.Capset(&header, &original[0]); err != nil {
				t.Errorf("failed to restore test capabilities: %v", err)
			}
		}()
		file, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		defer file.Close()
		if _, err := file.Write(make([]byte, size)); err != nil {
			return err
		}
		return file.Sync()
	}
	if err := write("small", 1024*1024); err != nil {
		t.Fatal(err)
	}
	id, err := getProjectID(filepath.Join(dir, "small"))
	if err != nil || id != projectID {
		t.Fatalf("new file project ID=%d error=%v", id, err)
	}
	used, hard, err := queryProjectQuotaBytes(projectID, dir, fsType)
	if err != nil || used < 1024*1024 || hard != 8*1024*1024 {
		t.Fatalf("quota after write: used=%d hard=%d error=%v", used, hard, err)
	}
	if err := write("large", 9*1024*1024); !errors.Is(err, unix.EDQUOT) && !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("expected quota rejection, got %v", err)
	}
	if err := setLimit(dir, projectID, 16*1024*1024); err != nil {
		t.Fatal(err)
	}
	if err := write("large", 9*1024*1024); err != nil {
		t.Fatalf("write after increasing the limit: %v", err)
	}
	_, hard, err = queryProjectQuotaBytes(projectID, dir, fsType)
	if err != nil || hard != 16*1024*1024 {
		t.Fatalf("updated hard limit=%d error=%v", hard, err)
	}
	// A failed cleanup must keep the real project ID available for the next attempt.
	originalControl := quotaControlFD
	quotaControlFD = func(int, uint32, uint32, *diskQuota) error { return unix.EIO }
	err = DeleteVolume(pool, filepath.Base(dir))
	quotaControlFD = originalControl
	if !errors.Is(err, unix.EIO) {
		t.Fatalf("expected cleanup failure, got %v", err)
	}
	if id, err := getProjectID(dir); err != nil || id != projectID {
		t.Fatalf("failed cleanup lost the directory project ID: id=%d error=%v", id, err)
	}
	if err := DeleteVolume(pool, filepath.Base(dir)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("volume directory still exists after cleanup: %v", err)
	}
	var cleared diskQuota
	if err := projectQuotaControl(pool, quotaGet, projectID, &cleared); err != nil && !errors.Is(err, unix.ESRCH) {
		t.Fatal(err)
	}
	if cleared.BlockHardLimit != 0 || cleared.BlockSoftLimit != 0 || cleared.InodeHardLimit != 0 || cleared.InodeSoftLimit != 0 {
		t.Fatalf("project limits remain after deletion: %+v", cleared)
	}
	t.Logf("%s quota enforcement, deletion and cleanup retries passed without /dev", fsType)
}

// Run on an isolated ext4/XFS pool to check IDs after a copy overwrites destination metadata.
func TestSnapshotRestoreProjectIDWithoutDeviceNodes(t *testing.T) {
	pool := os.Getenv("HPP_QUOTA_TEST_PATH")
	if pool == "" {
		t.Skip("set HPP_QUOTA_TEST_PATH to an isolated quota-enabled filesystem")
	}
	base, err := os.MkdirTemp(pool, "restore-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(base)
	const sourceID, destinationID = uint32(1003), uint32(1004)
	t.Cleanup(func() {
		for _, id := range []uint32{sourceID, destinationID} {
			if err := clearProjectQuota(pool, id); err != nil {
				t.Error(err)
			}
		}
	})
	source := filepath.Join(base, "source")
	destination := filepath.Join(base, "testname")
	for path, id := range map[string]uint32{source: sourceID, destination: destinationID} {
		if err := os.Mkdir(path, 0755); err != nil {
			t.Fatal(err)
		}
		if err := setProjectID(path, id); err != nil {
			t.Fatal(err)
		}
		if err := setProjectQuotaLimitBytes(path, id, 8<<20); err != nil {
			t.Fatal(err)
		}
	}
	sourceFile := filepath.Join(source, "original")
	if err := os.WriteFile(sourceFile, []byte("source data"), 0600); err != nil {
		t.Fatal(err)
	}
	controller := createControllerServer(base)
	controller.snapshotproviders[legacyStoragePoolName] = &mockSnapshotprovider{restore: func(_, path string) error {
		// Simulate copied metadata carrying the source ID on directories and files.
		if err := setProjectID(path, sourceID); err != nil {
			return err
		}
		if err := os.Mkdir(filepath.Join(path, "nested"), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(path, "nested", "copied"), []byte("restored data"), 0600); err != nil {
			return err
		}
		return os.Symlink(sourceFile, filepath.Join(path, "link"))
	}}
	oldRoot := poolOnRootDisk
	poolOnRootDisk = func(string) bool { return false }
	t.Cleanup(func() { poolOnRootDisk = oldRoot })
	req := createTestRequest()
	req.Parameters = map[string]string{enforceQuotaParam: "true"}
	req.CapacityRange.RequiredBytes = 8 << 20
	req.VolumeContentSource = &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Snapshot{Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: "snapshot"}}}
	// A retry must enforce quota on an existing directory and preserve it on failure.
	if err := clearProjectQuota(destination, destinationID); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(destination, "previous-attempt")
	if err := os.WriteFile(marker, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	originalControl := quotaControlFD
	quotaControlFD = func(int, uint32, uint32, *diskQuota) error { return unix.EIO }
	_, retryErr := controller.CreateVolume(context.Background(), req)
	quotaControlFD = originalControl
	if !errors.Is(retryErr, unix.EIO) {
		t.Fatalf("retry skipped quota enforcement: %v", retryErr)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep" {
		t.Fatalf("quota failure removed existing data: %q, %v", data, err)
	}
	if _, err := controller.CreateVolume(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	newFile := filepath.Join(destination, "nested", "new")
	if err := os.WriteFile(newFile, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{destination, filepath.Join(destination, "nested"), filepath.Join(destination, "nested", "copied"), newFile} {
		if id, err := getProjectID(path); err != nil || id != destinationID {
			t.Fatalf("restored inode %s: project=%d want=%d error=%v", path, id, destinationID, err)
		}
	}
	if id, err := getProjectID(sourceFile); err != nil || id != sourceID {
		t.Fatalf("restore changed the symlink target's project: %d, %v", id, err)
	}
	_, hard, err := readProjectQuotaBytes(destination, destinationID)
	if err != nil || hard != 8<<20 {
		t.Fatalf("restore changed destination limit: %d, %v", hard, err)
	}
	t.Log("restored files use the destination project; source and quota limit are unchanged")
}
