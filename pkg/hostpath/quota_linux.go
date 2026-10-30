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
	"errors"
	"fmt"
	"math"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	projectQuotaType = 2 // PRJQUOTA in linux/quota.h.
	quotaGet         = 0x800007
	quotaSet         = 0x800008
	quotaBlockLimits = 1
	quotaInodeLimits = 4
	quotaBlockTime   = 16
	quotaInodeTime   = 32
	quotaBlockBytes  = 1024
)

// diskQuota matches struct if_dqblk in linux/quota.h for both ext4 and XFS.
// Space usage is in bytes; block limits are in 1KiB units.
type diskQuota struct {
	BlockHardLimit uint64
	BlockSoftLimit uint64
	CurrentSpace   uint64
	InodeHardLimit uint64
	InodeSoftLimit uint64
	CurrentInodes  uint64
	BlockTime      uint64
	InodeTime      uint64
	Valid          uint32
}

// Keep the syscall replaceable so unit tests do not need privileged filesystems.
var quotaControlFD = quotactlFD

// Ask the kernel to read or update a project's quota using an open pool directory.
// The quota pointer lets the kernel read limits from, or write results into, the struct.
func quotactlFD(fd int, command uint32, id uint32, quota *diskQuota) error {
	_, _, errno := unix.Syscall6(unix.SYS_QUOTACTL_FD, uintptr(fd), uintptr(command),
		uintptr(id), uintptr(unsafe.Pointer(quota)), 0, 0)
	// Keep the quota struct alive until the kernel has finished using its address.
	runtime.KeepAlive(quota)
	if errno != 0 {
		return errno
	}
	return nil
}

// Open a directory on the pool, not its backing device. This also works through
// the CSI container's bind mount, without exposing the node's /dev directory.
func projectQuotaControl(path string, command uint32, id uint32, quota *diskQuota) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("failed to open quota filesystem at %s: %w", path, err)
	}
	defer unix.Close(fd)

	// QCMD combines the operation with the project-quota type.
	if err := quotaControlFD(fd, command<<8|projectQuotaType, id, quota); err != nil {
		if errors.Is(err, unix.ENOSYS) {
			return fmt.Errorf("failed to access project quota %d at %s: quotactl_fd or filesystem quota support is unavailable (needs Linux 5.14 or a kernel backport): %w", id, path, err)
		}
		return fmt.Errorf("failed to run project quota command %#x for project %d at %s: %w", command, id, path, err)
	}
	return nil
}

func readProjectQuotaBytes(path string, id uint32) (int64, int64, error) {
	var quota diskQuota
	if err := projectQuotaControl(path, quotaGet, id, &quota); err != nil {
		return 0, 0, err
	}
	if quota.CurrentSpace > math.MaxInt64 || quota.BlockHardLimit > math.MaxInt64/quotaBlockBytes {
		return 0, 0, fmt.Errorf("failed to read project quota %d at %s: usage or hard limit exceeds int64 bytes", id, path)
	}
	return int64(quota.CurrentSpace), int64(quota.BlockHardLimit) * quotaBlockBytes, nil
}

func setProjectQuotaLimitBytes(path string, id uint32, capacityBytes int64) error {
	if capacityBytes <= 0 {
		return fmt.Errorf("failed to set project quota %d at %s: capacity must be positive, got %d", id, path, capacityBytes)
	}
	// Round up without overflowing when the requested size is near MaxInt64.
	blocks := (uint64(capacityBytes)-1)/quotaBlockBytes + 1
	if blocks > math.MaxInt64/quotaBlockBytes {
		return fmt.Errorf("failed to set project quota %d at %s: rounded capacity exceeds int64 bytes", id, path)
	}
	quota := diskQuota{BlockHardLimit: blocks, Valid: quotaBlockLimits}
	// Only change block limits. Leave inode limits, usage and grace times alone.
	return projectQuotaControl(path, quotaSet, id, &quota)
}

// Zero the project's limits and timers, leaving usage accounting to the kernel.
// The filesystem may keep an empty quota record; this does not delete a table row.
func clearProjectQuota(path string, id uint32) error {
	if id == 0 {
		return fmt.Errorf("refusing to clear quotas for the default project")
	}
	quota := diskQuota{Valid: quotaBlockLimits | quotaInodeLimits | quotaBlockTime | quotaInodeTime}
	return projectQuotaControl(path, quotaSet, id, &quota)
}
