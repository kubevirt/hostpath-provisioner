package hostpath

/*
* Important distinctions between volPath and mount
* poolPath - path where the logical PVC subdirectories will be stored
* volPath - PVC+UID; the directory that recieves and contains the project ID
* mount - identifies the node filesystem root path where the quotas will be tracked for each project id (id -> x GiB)
 */

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"
)

const (
	maxProjectID = math.MaxInt32 // 2147483647; keep the existing allocation range
	minProjectID = 1             // 0 means "no project"
)

// common Linux FS types used on k8s nodes
const (
	MagicExt4 = 0xEF53
	MagicXfs  = 0x58465342

	ext4 = "ext4"
	xfs  = "xfs"
)

const (
	// _IOR('X', 31, struct fsxattr) on 64-bit Linux. Not in this vendored x/sys.
	fsIOCGetXattr = 0x801C581F
	// _IOW('X', 32, struct fsxattr). Pair of fsIOCGetXattr.
	fsIOCSetXattr = 0x401C5820

	// New files created under this directory keep the same project ID.
	fsXFlagProjInherit = 0x00000200
)

// fsxattr matches struct fsxattr in <linux/fs.h>. Field order and sizes must
// match the kernel or the project ID read back is garbage.
//
//	__u32 fsx_xflags;
//	__u32 fsx_extsize;
//	__u32 fsx_nextents;
//	__u32 fsx_projid;
//	__u32 fsx_cowextsize;
//	unsigned char fsx_pad[8];
type fsxattr struct {
	Xflags     uint32
	Extsize    uint32
	Nextents   uint32
	Projid     uint32
	Cowextsize uint32
	Pad        [8]byte
}

var (
	storagePoolLocks sync.Map // map[string]*sync.Mutex
)

// Use one lock per pool to coordinate quota assignment and volume deletion.
// Operations on different pools can run at the same time.
func storagePoolLock(poolPath string) *sync.Mutex {
	klog.V(4).Infof("getting storage pool lock for %s", poolPath)
	key := filepath.Clean(poolPath)
	lock, _ := storagePoolLocks.LoadOrStore(key, &sync.Mutex{})
	return lock.(*sync.Mutex)
}

// committedQuotaBytes is the sum of hard limits on immediate children of baseDir (aka each PVC).
func committedQuotaBytes(baseDir string) (int64, error) {
	fsType, err := getFilesystemType(baseDir)
	if err != nil {
		return 0, fmt.Errorf("failed to determine filesystem type for pool %s: %w", baseDir, err)
	}
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return 0, fmt.Errorf("failed to read pool directory %s: %w", baseDir, err)
	}
	var committed int64
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		limit, err := projectHardLimitBytes(filepath.Join(baseDir, entry.Name()), baseDir, fsType)
		if err != nil {
			return 0, fmt.Errorf("failed to read quota limit for volume %s: %w", entry.Name(), err)
		}
		committed += limit
	}
	return committed, nil
}

// projectHardLimitBytes returns the kernel hard limit for dir's project, in bytes.
// The inode only stores the project ID (0 means no quota). The byte cap lives
// in the filesystem quota table, which we read through a directory on that mount.
func projectHardLimitBytes(dir, mount, fsType string) (int64, error) {
	_, hard, err := projectUsageAndHardLimitBytes(dir, mount, fsType)
	return hard, err
}

// projectUsageAndHardLimitBytes returns the current usage and hard limit for
// dir's project in bytes. A directory without a project ID returns zeroes.
func projectUsageAndHardLimitBytes(dir, mount, fsType string) (int64, int64, error) {
	id, err := getProjectID(dir)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to read project ID for %s: %w", dir, err)
	}
	if id == 0 {
		return 0, 0, nil
	}

	return queryProjectQuotaBytes(id, mount, fsType)
}

func queryProjectQuotaBytes(id uint32, mount, fsType string) (int64, int64, error) {
	switch fsType {
	case xfs, ext4:
		return readProjectQuotaBytes(mount, id)
	default:
		return 0, 0, fmt.Errorf("failed to query project quota: unsupported filesystem %q", fsType)
	}
}

// projectQuotaStatsBytes looks up the filesystem containing dir and returns
// that directory project's current used and hard-limit bytes.
func projectQuotaStatsBytes(dir string) (int64, int64, error) {
	mount, err := fileSystemMount(dir)
	if err != nil {
		klog.Errorf("failed to get project quota stats: unable to resolve filesystem mount for %s: %v", dir, err)
		return 0, 0, fmt.Errorf("failed to resolve filesystem mount for %s: %w", dir, err)
	}
	fsType, err := getFilesystemType(dir)
	if err != nil {
		klog.Errorf("failed to get project quota stats: unable to determine filesystem type for %s: %v", dir, err)
		return 0, 0, fmt.Errorf("failed to determine filesystem type for %s: %w", dir, err)
	}
	used, hardLimit, err := projectUsageAndHardLimitBytes(dir, mount, fsType)
	if err != nil {
		klog.Errorf("failed to get project quota stats: unable to query quota for volume %s on mount %s (filesystem %s): %v", dir, mount, fsType, err)
		return 0, 0, fmt.Errorf("failed to query project quota for volume %s on mount %s: %w", dir, mount, err)
	}
	return used, hardLimit, nil
}

// helper to set project id at a given path
func setProjectID(path string, projectID uint32) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("failed to open %s to set project ID: %w", path, err)
	}
	defer unix.Close(fd)

	var attr fsxattr
	// read current struct first so other inode flags are preserved
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(fsIOCGetXattr), uintptr(unsafe.Pointer(&attr)))
	if errno != 0 {
		return fmt.Errorf("failed to read filesystem attributes for %s: %w", path, errno)
	}
	attr.Projid = projectID
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return fmt.Errorf("failed to inspect %s: %w", path, err)
	}
	// Files get the project ID; only directories pass it on to new children.
	attr.Xflags &^= fsXFlagProjInherit
	if stat.Mode&unix.S_IFMT == unix.S_IFDIR {
		attr.Xflags |= fsXFlagProjInherit
	}
	_, _, errno = unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(fsIOCSetXattr), uintptr(unsafe.Pointer(&attr)))
	if errno != 0 {
		return fmt.Errorf("failed to set project ID %d for %s: %w", projectID, path, errno)
	}
	return nil
}

// Apply the destination's ID to restored contents without following symlinks.
func setRestoredProjectID(root string, projectID uint32) error {
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if !entry.IsDir() && !entry.Type().IsRegular() {
			return fmt.Errorf("unsupported restored file type at %s", path)
		}
		if err := setProjectID(path, projectID); err != nil {
			return fmt.Errorf("failed to assign restored project %d at %s: %w", projectID, path, err)
		}
		return nil
	})
	if err == nil {
		klog.Infof("assigned project ID to restored contents: volume=%s projectID=%d", root, projectID)
	}
	return err
}

// getProjectID returns the project ID stored on an inode.
func getProjectID(path string) (uint32, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, fmt.Errorf("failed to open %s to read project ID: %w", path, err)
	}
	defer unix.Close(fd)

	var attr fsxattr
	// IoctlSetPointerInt only passes an int. This ioctl fills a struct, so call ioctl directly.
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(fsIOCGetXattr), uintptr(unsafe.Pointer(&attr)))
	if errno != 0 {
		return 0, fmt.Errorf("failed to read filesystem attributes for %s: %w", path, errno)
	}
	return attr.Projid, nil
}

// Other pool filesystems never receive project quotas from this driver.
func projectIDForDeletion(path string) (uint32, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, err
	}
	if stat.Type != MagicExt4 && stat.Type != MagicXfs {
		return 0, nil
	}
	return getProjectID(path)
}

// Keep the directory and its ID until quota cleanup succeeds, so retries know
// which quota to clear. The caller holds the pool lock to prevent ID reuse.
func deleteQuotaVolume(path, poolPath string, id uint32) error {
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(path, entry.Name())); err != nil {
			return err
		}
	}
	if err := clearProjectQuota(poolPath, id); err != nil {
		return fmt.Errorf("failed to clear quota for project %d in pool %s: %w", id, poolPath, err)
	}
	klog.Infof("cleared project quota limits: pool=%s projectID=%d", poolPath, id)
	// Removing the last directory also removes its project ID attribute.
	return os.Remove(path)
}

// Check only the pool and its immediate volume directories for used project IDs.
// Workload subdirectories inherit the volume ID and do not need to be scanned.
func getNextProjectID(baseDir string) (uint32, error) {
	usedIDs := make(map[uint32]struct{})
	poolID, err := getProjectID(baseDir)
	if err != nil {
		return 0, fmt.Errorf("failed to read project ID for pool %s: %w", baseDir, err)
	}
	usedIDs[poolID] = struct{}{}
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return 0, fmt.Errorf("failed to read pool %s for project IDs: %w", baseDir, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(baseDir, entry.Name())
		id, err := getProjectID(path)
		if err != nil {
			return 0, fmt.Errorf("failed to read project ID for %s: %w", path, err)
		}
		usedIDs[id] = struct{}{}
	}

	for candidate := uint32(maxProjectID); ; candidate-- {
		if _, used := usedIDs[candidate]; !used {
			return candidate, nil
		}
		if candidate == minProjectID {
			break
		}
	}

	return 0, fmt.Errorf("failed to allocate project ID: no free IDs in range [%d, %d]", minProjectID, maxProjectID)
}

// getFilesystemType looks at the disk under path and returns "ext4" or "xfs".
// Only these filesystems support project quotas in this driver.
func getFilesystemType(path string) (string, error) {
	var stat unix.Statfs_t

	err := unix.Statfs(path, &stat)
	if err != nil {
		return "", fmt.Errorf("failed to stat filesystem for %s: %w", path, err)
	}

	switch stat.Type {
	case MagicExt4:
		return ext4, nil
	case MagicXfs:
		return xfs, nil
	default:
		return "", fmt.Errorf("failed to determine filesystem type for %s: unsupported filesystem magic %#x", path, stat.Type)
	}
}

// assignProjectID reuses or allocates a project ID and applies its quota limit.
// New volumes are checked against the pool's committed capacity first.
func assignProjectID(volPath, volID string, capacityBytes, poolCapacity int64) (uint32, error) {
	// poolPath is the logical HPP directory containing sibling volumes. It is
	// used to scan those directories and calculate committed capacity. Unlike
	// fileSystemMount(volPath), it is not necessarily a mount point: the pool
	// may simply be a directory on a larger mounted filesystem (for example,
	// poolPath=/var/hpvolumes while fileSystemMount(volPath) returns "/").
	poolPath := filepath.Dir(volPath)

	// locking pool path so race conditions are avoided
	poolLock := storagePoolLock(poolPath)
	poolLock.Lock()
	defer poolLock.Unlock()

	projectID, err := getProjectID(volPath)
	if err != nil {
		return 0, fmt.Errorf("failed to read existing project ID for volume %s: %w", volID, err)
	}
	if projectID == 0 {
		committed, err := committedQuotaBytes(poolPath)
		if err != nil {
			return 0, fmt.Errorf("failed to calculate committed quota for pool %s: %w", poolPath, err)
		}
		if committed+capacityBytes > poolCapacity {
			return 0, status.Errorf(codes.ResourceExhausted,
				"failed to reserve quota: committed %d + requested %d exceeds pool capacity %d", committed, capacityBytes, poolCapacity,
			)
		}

		projectID, err = getNextProjectID(poolPath)
		if err != nil {
			return 0, fmt.Errorf("failed to allocate project ID for volume %s: %w", volID, err)
		}
	}

	// Retry the quota setup even if an earlier attempt already assigned the ID.
	fsType, err := getFilesystemType(volPath)
	if err != nil {
		return 0, fmt.Errorf("failed to determine filesystem type for volume %s: %w", volID, err)
	}

	switch fsType {
	case ext4:
		err = setExt4ProjectQuota(volPath, projectID, capacityBytes)
	case xfs:
		err = setXfsProjectQuota(volPath, projectID, capacityBytes)
	default:
		err = fmt.Errorf("failed to apply project quota: unsupported filesystem %q", fsType)
	}
	if err != nil {
		return 0, fmt.Errorf("failed to apply project quota to volume %s: %w", volID, err)
	}
	klog.Infof("applied project quota: volume=%s projectID=%d limitBytes=%d", volPath, projectID, capacityBytes)
	return projectID, nil
}

// fileSystemMount returns the disk mount that contains path.
// For /var/hpvolumes/pvc-abc that is often /var/hpvolumes, or / if the
// pool is just a folder on the root disk. Quota limits are stored there.
func fileSystemMount(path string) (string, error) {
	infos, err := getMountInfos("-T", path)
	if err != nil {
		return "", fmt.Errorf("failed to find mount containing %s: %w", path, err)
	}
	if len(infos) != 1 {
		return "", fmt.Errorf("failed to find a unique mount for %s: expected 1, got %d", path, len(infos))
	}
	return infos[0].Target, nil
}

// Set project IDs on directory inodes and limits in the filesystem quota table.
func setExt4ProjectQuota(volPath string, projectID uint32, capacityBytes int64) error {
	return setFilesystemProjectQuota(volPath, projectID, capacityBytes, ext4)
}

// XFS supports the same quota commands as ext4 through quotactl_fd.
func setXfsProjectQuota(volPath string, projectID uint32, capacityBytes int64) error {
	return setFilesystemProjectQuota(volPath, projectID, capacityBytes, xfs)
}

func setFilesystemProjectQuota(volPath string, projectID uint32, capacityBytes int64, fsType string) error {
	// The ioctl tags the directory and makes new files inherit its project ID.
	if err := setProjectID(volPath, projectID); err != nil {
		return fmt.Errorf("failed to assign %s project ID %d to volume %s: %w", fsType, projectID, volPath, err)
	}
	if err := setProjectQuotaLimitBytes(volPath, projectID, capacityBytes); err != nil {
		return fmt.Errorf("failed to set %s quota limit for project %d on volume %s: %w", fsType, projectID, volPath, err)
	}
	return nil
}
