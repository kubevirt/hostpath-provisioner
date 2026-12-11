/*
Copyright 2021 The hostpath provisioner Authors.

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
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/utils/mount"
)

const (
	testNode = "testNode"
)

func Test_NodeExpandVolume(t *testing.T) {
	RegisterTestingT(t)
	nodeServer := createNodeServer(testNode)
	resp, err := nodeServer.NodeExpandVolume(context.TODO(), &csi.NodeExpandVolumeRequest{})
	Expect(resp).To(BeNil(), "Expected no response")
	Expect(err).To(HaveOccurred())
	Expect(err).To(BeEquivalentTo(status.Error(codes.Unimplemented, "NodeExpandVolume is not supported")))
}

func Test_NodeGetVolumeStatsValidation(t *testing.T) {
	RegisterTestingT(t)
	nodeServer := createNodeServer(testNode)
	t.Run("missing volume ID", func(t *testing.T) {
		_, err := nodeServer.NodeGetVolumeStats(context.TODO(), &csi.NodeGetVolumeStatsRequest{})
		Expect(err).To(BeEquivalentTo(status.Error(codes.InvalidArgument, "volume ID not provided")))
	})

	t.Run("missing volume path", func(t *testing.T) {
		_, err := nodeServer.NodeGetVolumeStats(context.TODO(), &csi.NodeGetVolumeStatsRequest{
			VolumeId: "abcd",
		})
		Expect(err).To(BeEquivalentTo(status.Error(codes.InvalidArgument, "volume path not provided")))
	})
	t.Run("invalid volume path", func(t *testing.T) {
		_, err := nodeServer.NodeGetVolumeStats(context.TODO(), &csi.NodeGetVolumeStatsRequest{
			VolumeId:   "abcd",
			VolumePath: "/invalidpath",
		})
		_, expectedWrappedErr := os.Stat("/invalidpath")
		Expect(err).To(BeEquivalentTo(status.Errorf(codes.NotFound, "Could not get file information from %s: %+v", "/invalidpath", expectedWrappedErr)))
	})
}

func Test_NodeGetVolumeStatsHealthy(t *testing.T) {
	RegisterTestingT(t)
	defer func() {
		checkMountPointExistsFunc = checkMountPointExist
	}()

	checkMountPointExistsFunc = func(volumePath string) (bool, error) {
		// Mount point exists!
		return true, nil
	}

	tempDir, err := os.MkdirTemp(os.TempDir(), "")
	Expect(err).ToNot(HaveOccurred())
	defer os.RemoveAll(tempDir)

	nodeServer := createNodeServer(testNode)
	resp, err := nodeServer.NodeGetVolumeStats(context.TODO(), &csi.NodeGetVolumeStatsRequest{
		VolumeId:   "abcd",
		VolumePath: tempDir,
	})
	Expect(err).ToNot(HaveOccurred())
	Expect(resp.VolumeCondition.Abnormal).To(BeFalse())
	Expect(resp.Usage[0].Available).To(BeNumerically(">", 0))
}

func TestNodeGetVolumeStatsReportsProjectQuota(t *testing.T) {
	RegisterTestingT(t)

	pool, err := os.MkdirTemp("", "hpp-pool")
	Expect(err).ToNot(HaveOccurred())
	defer os.RemoveAll(pool)
	Expect(os.Mkdir(filepath.Join(pool, "pvc-123"), 0755)).To(Succeed())

	oldStats := getPVStatsFunc
	oldQuotaStats := ProjectQuotaStatsFunc
	oldRootDisk := poolOnRootDisk
	defer func() {
		getPVStatsFunc = oldStats
		ProjectQuotaStatsFunc = oldQuotaStats
		poolOnRootDisk = oldRootDisk
	}()
	getPVStatsFunc = func(string) (int64, int64, int64, int64, int64, int64, error) {
		return 900, 1000, 100, 10, 8, 2, nil
	}
	poolOnRootDisk = func(string) bool { return false }
	ProjectQuotaStatsFunc = func(path string) (int64, int64, error) {
		Expect(path).To(Equal(filepath.Join(pool, "pvc-123")))
		return 200, 500, nil
	}

	nodeServer := NewHostPathNode(&Config{
		NodeID:  testNode,
		Mounter: mount.NewFakeMounter([]mount.MountPoint{}),
		StoragePoolInfo: map[string]StoragePoolInfo{
			"quota-pool": {Name: "quota-pool", Path: pool},
		},
	})

	resp, err := nodeServer.NodeGetVolumeStats(context.TODO(), &csi.NodeGetVolumeStatsRequest{
		VolumeId:   "pvc-123",
		VolumePath: pool,
	})
	Expect(err).ToNot(HaveOccurred())
	Expect(resp.Usage[0].Total).To(Equal(int64(500)))
	Expect(resp.Usage[0].Used).To(Equal(int64(200)))
	Expect(resp.Usage[0].Available).To(Equal(int64(300)))

	// The sanity mock returns no quota, so the normal filesystem stats must be kept.
	ProjectQuotaStatsFunc = func(string) (int64, int64, error) { return 0, 0, nil }
	resp, err = nodeServer.NodeGetVolumeStats(context.TODO(), &csi.NodeGetVolumeStatsRequest{
		VolumeId:   "pvc-123",
		VolumePath: pool,
	})
	Expect(err).ToNot(HaveOccurred())
	Expect(resp.Usage[0].Total).To(Equal(int64(1000)))
	Expect(resp.Usage[0].Used).To(Equal(int64(100)))
	Expect(resp.Usage[0].Available).To(Equal(int64(900)))
}

func Test_NodeGetVolumeStatsUnhealthy(t *testing.T) {
	RegisterTestingT(t)
	defer func() {
		checkMountPointExistsFunc = checkMountPointExist
	}()

	checkMountPointExistsFunc = func(volumePath string) (bool, error) {
		// Mount point missing exists!
		return false, nil
	}

	tempDir, err := os.MkdirTemp(os.TempDir(), "")
	Expect(err).ToNot(HaveOccurred())
	defer os.RemoveAll(tempDir)

	nodeServer := createNodeServer(testNode)
	resp, err := nodeServer.NodeGetVolumeStats(context.TODO(), &csi.NodeGetVolumeStatsRequest{
		VolumeId:   "abcd",
		VolumePath: tempDir,
	})
	Expect(err).ToNot(HaveOccurred())
	Expect(resp.VolumeCondition.Abnormal).To(BeTrue())
	Expect(resp.Usage[0].Available).To(BeNumerically(">", 0))
}

func Test_NodeGetInfo(t *testing.T) {
	RegisterTestingT(t)
	nodeServer := createNodeServer(testNode)
	resp, err := nodeServer.NodeGetInfo(context.TODO(), &csi.NodeGetInfoRequest{})
	Expect(err).ToNot(HaveOccurred())
	Expect(resp.NodeId).To(Equal(testNode))
	Expect(resp.AccessibleTopology).ToNot(BeNil())
	if v, ok := resp.AccessibleTopology.Segments[TopologyKeyNode]; !ok {
		t.Errorf("Unable to find topology key in Segments")
	} else {
		Expect(v).To(Equal(testNode))
	}
}

func Test_NodeGetStageVolume(t *testing.T) {
	RegisterTestingT(t)
	nodeServer := createNodeServer(testNode)
	_, err := nodeServer.NodeStageVolume(context.TODO(), &csi.NodeStageVolumeRequest{})
	Expect(err).To(BeEquivalentTo(status.Error(codes.Unimplemented, "NodeStageVolume is not supported")))
}

func Test_NodeGetUnstageVolume(t *testing.T) {
	RegisterTestingT(t)
	nodeServer := createNodeServer(testNode)
	_, err := nodeServer.NodeUnstageVolume(context.TODO(), &csi.NodeUnstageVolumeRequest{})
	Expect(err).To(BeEquivalentTo(status.Error(codes.Unimplemented, "NodeUnstageVolume is not supported")))
}

func Test_NodeUnpublishVolumeValidation(t *testing.T) {
	RegisterTestingT(t)
	nodeServer := createNodeServer(testNode)
	_, err := nodeServer.NodeUnpublishVolume(context.TODO(), &csi.NodeUnpublishVolumeRequest{})
	Expect(err).To(BeEquivalentTo(status.Error(codes.InvalidArgument, "volume ID not provided")))
	_, err = nodeServer.NodeUnpublishVolume(context.TODO(), &csi.NodeUnpublishVolumeRequest{
		VolumeId: "abcd",
	})
	Expect(err).To(BeEquivalentTo(status.Error(codes.InvalidArgument, "target path not provided")))
}

func Test_NodeUnpublishVolumeNotMount(t *testing.T) {
	RegisterTestingT(t)
	nodeServer := createNodeServer(testNode)
	tempDir, err := os.MkdirTemp(os.TempDir(), "")
	Expect(err).ToNot(HaveOccurred())
	defer os.RemoveAll(tempDir)

	//Verifying the directory exists
	_, err = os.Stat(tempDir)
	Expect(err).ToNot(HaveOccurred())

	_, err = nodeServer.NodeUnpublishVolume(context.TODO(), &csi.NodeUnpublishVolumeRequest{
		VolumeId:   "abcd",
		TargetPath: tempDir,
	})
	Expect(err).ToNot(HaveOccurred())
	//Verifying the directory no longer exists
	_, err = os.Stat(tempDir)
	Expect(err).To(HaveOccurred())
	Expect(os.IsNotExist(err)).To(BeTrue())
	// Repeat call to ensure idempotency
	_, err = nodeServer.NodeUnpublishVolume(context.TODO(), &csi.NodeUnpublishVolumeRequest{
		VolumeId:   "abcd",
		TargetPath: tempDir,
	})
	Expect(err).ToNot(HaveOccurred())
}

func Test_NodeUnpublishVolumeMount(t *testing.T) {
	tempDir, err := os.MkdirTemp(os.TempDir(), "")
	Expect(err).ToNot(HaveOccurred())
	defer os.RemoveAll(tempDir)
	RegisterTestingT(t)
	nodeServer := createNodeServer(testNode)
	fakeMounter := mount.NewFakeMounter([]mount.MountPoint{
		{
			Device: "/dev/test",
			Path:   tempDir,
			Type:   "disk",
		},
	})
	fakeMounter.UnmountFunc = func(path string) error {
		Expect(path).To(Equal(tempDir))
		return nil
	}
	nodeServer.cfg.Mounter = fakeMounter

	//Verifying the directory exists
	_, err = os.Stat(tempDir)
	Expect(err).ToNot(HaveOccurred())

	_, err = nodeServer.NodeUnpublishVolume(context.TODO(), &csi.NodeUnpublishVolumeRequest{
		VolumeId:   "abcd",
		TargetPath: tempDir,
	})
	Expect(err).ToNot(HaveOccurred())
	//Verifying the directory no longer exists
	_, err = os.Stat(tempDir)
	Expect(err).To(HaveOccurred())
	Expect(os.IsNotExist(err)).To(BeTrue())
	// Repeat call to ensure idempotency
	_, err = nodeServer.NodeUnpublishVolume(context.TODO(), &csi.NodeUnpublishVolumeRequest{
		VolumeId:   "abcd",
		TargetPath: tempDir,
	})
	Expect(err).ToNot(HaveOccurred())
}

func Test_NodeUnpublishVolumeMountLikelyError(t *testing.T) {
	tempDir, err := os.MkdirTemp(os.TempDir(), "")
	Expect(err).ToNot(HaveOccurred())
	defer os.RemoveAll(tempDir)
	RegisterTestingT(t)
	nodeServer := createNodeServer(testNode)
	fakeMounter := mount.NewFakeMounter([]mount.MountPoint{
		{
			Device: "/dev/test",
			Path:   tempDir,
			Type:   "disk",
		},
	})
	fakeMounter.MountCheckErrors = make(map[string]error)
	fakeMounter.MountCheckErrors[tempDir] = fmt.Errorf("likelyMountError")
	nodeServer.cfg.Mounter = fakeMounter

	_, err = nodeServer.NodeUnpublishVolume(context.TODO(), &csi.NodeUnpublishVolumeRequest{
		VolumeId:   "abcd",
		TargetPath: tempDir,
	})
	Expect(err).To(HaveOccurred())
	Expect(err.Error()).To(ContainSubstring("likelyMountError"))
}

func Test_NodeUnpublishVolumeMountUnmountError(t *testing.T) {
	tempDir, err := os.MkdirTemp(os.TempDir(), "")
	Expect(err).ToNot(HaveOccurred())
	defer os.RemoveAll(tempDir)
	RegisterTestingT(t)
	nodeServer := createNodeServer(testNode)
	fakeMounter := mount.NewFakeMounter([]mount.MountPoint{
		{
			Device: "/dev/test",
			Path:   tempDir,
			Type:   "disk",
		},
	})
	fakeMounter.UnmountFunc = func(path string) error {
		Expect(path).To(Equal(tempDir))
		return fmt.Errorf("unmountError")
	}
	nodeServer.cfg.Mounter = fakeMounter

	_, err = nodeServer.NodeUnpublishVolume(context.TODO(), &csi.NodeUnpublishVolumeRequest{
		VolumeId:   "abcd",
		TargetPath: tempDir,
	})
	Expect(err).To(HaveOccurred())
	Expect(err.Error()).To(ContainSubstring("unmountError"))
}

func Test_NodeUnpublishVolumePreservesNonEmptyTarget(t *testing.T) {
	RegisterTestingT(t)
	nodeServer := createNodeServer(testNode)
	target := filepath.Join(t.TempDir(), "target")
	Expect(os.Mkdir(target, 0750)).To(Succeed())
	file := filepath.Join(target, "data")
	Expect(os.WriteFile(file, []byte("keep"), 0600)).To(Succeed())

	_, err := nodeServer.NodeUnpublishVolume(context.TODO(), &csi.NodeUnpublishVolumeRequest{
		VolumeId:   "abcd",
		TargetPath: target,
	})
	Expect(err).To(HaveOccurred())
	Expect(os.ReadFile(file)).To(BeEquivalentTo("keep"))
}

func Test_NodeUnpublishVolumeStatError(t *testing.T) {
	RegisterTestingT(t)
	nodeServer := createNodeServer(testNode)
	parent := filepath.Join(t.TempDir(), "file")
	Expect(os.WriteFile(parent, nil, 0600)).To(Succeed())

	_, err := nodeServer.NodeUnpublishVolume(context.TODO(), &csi.NodeUnpublishVolumeRequest{
		VolumeId:   "abcd",
		TargetPath: filepath.Join(parent, "target"),
	})
	Expect(err).To(MatchError(ContainSubstring("not a directory")))
}

func Test_validateRequestCapabilties(t *testing.T) {
	RegisterTestingT(t)
	nodeServer := createNodeServer(testNode)
	t.Run("missing request", func(t *testing.T) {
		err := nodeServer.validateRequestCapabilties(nil)
		Expect(err).To(HaveOccurred())
		Expect(err).To(BeEquivalentTo(status.Error(codes.InvalidArgument, "missing request")))
	})
	t.Run("missing volume ID", func(t *testing.T) {
		err := nodeServer.validateRequestCapabilties(&csi.NodePublishVolumeRequest{})
		Expect(err).To(HaveOccurred())
		Expect(err).To(BeEquivalentTo(status.Error(codes.InvalidArgument, "volume ID not provided")))
	})
	t.Run("missing target path", func(t *testing.T) {
		err := nodeServer.validateRequestCapabilties(&csi.NodePublishVolumeRequest{
			VolumeId: "abcd",
		})
		Expect(err).To(HaveOccurred())
		Expect(err).To(BeEquivalentTo(status.Error(codes.InvalidArgument, "target path not provided")))
	})
	t.Run("missing volume capability", func(t *testing.T) {
		err := nodeServer.validateRequestCapabilties(&csi.NodePublishVolumeRequest{
			VolumeId:   "abcd",
			TargetPath: "/test",
		})
		Expect(err).To(HaveOccurred())
		Expect(err).To(BeEquivalentTo(status.Error(codes.InvalidArgument, "volume capability not provided")))
	})
	t.Run("valid request", func(t *testing.T) {
		err := nodeServer.validateRequestCapabilties(&csi.NodePublishVolumeRequest{
			VolumeId:         "abcd",
			TargetPath:       "/test",
			VolumeCapability: &csi.VolumeCapability{},
		})
		Expect(err).ToNot(HaveOccurred())
	})
}

func Test_validateNodePublishRequest(t *testing.T) {
	RegisterTestingT(t)
	nodeServer := createNodeServer(testNode)

	t.Run("missing capability", func(t *testing.T) {
		err := nodeServer.validateNodePublishRequest(&csi.NodePublishVolumeRequest{
			VolumeId:         "abcd",
			TargetPath:       "/test",
			VolumeCapability: &csi.VolumeCapability{},
		})
		Expect(err).To(HaveOccurred())
		Expect(err).To(BeEquivalentTo(status.Error(codes.InvalidArgument, "can only publish a non-block volume")))
	})
	t.Run("block volume capability", func(t *testing.T) {
		err := nodeServer.validateNodePublishRequest(&csi.NodePublishVolumeRequest{
			VolumeId:   "abcd",
			TargetPath: "/test",
			VolumeCapability: &csi.VolumeCapability{
				AccessType: &csi.VolumeCapability_Block{
					Block: &csi.VolumeCapability_BlockVolume{},
				},
			},
		})
		Expect(err).To(HaveOccurred())
		Expect(err).To(BeEquivalentTo(status.Error(codes.InvalidArgument, "cannot publish a non-block volume as block volume")))
	})
	t.Run("valid request", func(t *testing.T) {
		err := nodeServer.validateNodePublishRequest(&csi.NodePublishVolumeRequest{
			VolumeId:   "abcd",
			TargetPath: "/test",
			VolumeCapability: &csi.VolumeCapability{
				AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{},
				},
			},
		})
		Expect(err).ToNot(HaveOccurred())
	})
}

func Test_NodePublishVolumeValidMountPoint(t *testing.T) {
	RegisterTestingT(t)
	tempDir, err := os.MkdirTemp(os.TempDir(), "")
	Expect(err).ToNot(HaveOccurred())
	defer os.RemoveAll(tempDir)
	nodeServer := createNodeServer(testNode)
	fakeMounter := mount.NewFakeMounter([]mount.MountPoint{})
	nodeServer.cfg.Mounter = fakeMounter
	_, err = nodeServer.NodePublishVolume(context.TODO(), &csi.NodePublishVolumeRequest{
		VolumeId:   "abcd",
		TargetPath: filepath.Join(tempDir, validVolId),
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{
					FsType: "ext4",
				},
			},
		},
	})
	Expect(err).ToNot(HaveOccurred())
	Expect(len(fakeMounter.GetLog())).To(Equal(1))
	mountAction := fakeMounter.GetLog()[0]
	Expect(mountAction.Action).To(Equal(mount.FakeActionMount))
	Expect(mountAction.Target).To(Equal(filepath.Join(tempDir, validVolId)))
	Expect(mountAction.Source).To(Equal("abcd"))
	Expect(mountAction.FSType).To(Equal("ext4"))
	Expect(len(fakeMounter.MountPoints)).To(Equal(1))
	mountPoint := fakeMounter.MountPoints[0]
	Expect(mountPoint.Opts).To(ContainElement("bind"))
}

func Test_NodePublishVolumeEphemeral(t *testing.T) {
	RegisterTestingT(t)
	tempDir, err := os.MkdirTemp(os.TempDir(), "")
	Expect(err).ToNot(HaveOccurred())
	defer os.RemoveAll(tempDir)
	nodeServer := createNodeServer(testNode)
	fakeMounter := mount.NewFakeMounter([]mount.MountPoint{})
	nodeServer.cfg.Mounter = fakeMounter
	nodeServer.cfg.DefaultStoragePoolName = legacyStoragePoolName
	nodeServer.cfg.StoragePoolInfo = make(map[string]StoragePoolInfo)
	nodeServer.cfg.StoragePoolInfo[legacyStoragePoolName] = StoragePoolInfo{
		Path: tempDir,
	}
	origQuota := applyVolumeQuota
	applyVolumeQuota = func(volPath, volID string, capacityBytes, poolCapacity int64) error {
		return nil
	}
	defer func() { applyVolumeQuota = origQuota }()
	origRoot := poolOnRootDisk
	poolOnRootDisk = func(string) bool { return false }
	defer func() { poolOnRootDisk = origRoot }()
	_, err = nodeServer.NodePublishVolume(context.TODO(), &csi.NodePublishVolumeRequest{
		VolumeId: "csi-abcd",
		VolumeContext: map[string]string{
			ephemeralContextKey: "true",
			ephemeralSizeKey:    "1Gi",
		},
		TargetPath: filepath.Join(tempDir, validVolId),
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{
					FsType: "ext4",
				},
			},
		},
	})
	Expect(err).ToNot(HaveOccurred())
	info, err := os.Stat(filepath.Join(tempDir, "csi-abcd"))
	Expect(err).ToNot(HaveOccurred())
	Expect(info.IsDir()).To(BeTrue())
	Expect(len(fakeMounter.GetLog())).To(Equal(1))
	mountAction := fakeMounter.GetLog()[0]
	Expect(mountAction.Action).To(Equal(mount.FakeActionMount))
	Expect(mountAction.Target).To(Equal(filepath.Join(tempDir, validVolId)))
	Expect(mountAction.Source).To(Equal(filepath.Join(tempDir, "csi-abcd")))
	Expect(mountAction.FSType).To(Equal("ext4"))
	Expect(len(fakeMounter.MountPoints)).To(Equal(1))
	mountPoint := fakeMounter.MountPoints[0]
	Expect(mountPoint.Opts).To(ContainElement("bind"))
	t.Log("Unpublish ephemeral")
	_, err = nodeServer.NodeUnpublishVolume(context.TODO(), &csi.NodeUnpublishVolumeRequest{
		VolumeId:   "csi-abcd",
		TargetPath: filepath.Join(tempDir, validVolId),
	})
	Expect(err).ToNot(HaveOccurred())
	_, err = os.Stat(filepath.Join(tempDir, "csi-abcd"))
	Expect(err).To(HaveOccurred())
	Expect(os.IsNotExist(err)).To(BeTrue())
	t.Log("Unpublish ephemeral again")
	_, err = nodeServer.NodeUnpublishVolume(context.TODO(), &csi.NodeUnpublishVolumeRequest{
		VolumeId:   "csi-abcd",
		TargetPath: filepath.Join(tempDir, validVolId),
	})
	Expect(err).ToNot(HaveOccurred())
	_, err = os.Stat(filepath.Join(tempDir, "csi-abcd"))
	Expect(err).To(HaveOccurred())
	Expect(os.IsNotExist(err)).To(BeTrue())
}

func Test_NodePublishVolumeValidMountPointReadOnly(t *testing.T) {
	RegisterTestingT(t)
	tempDir, err := os.MkdirTemp(os.TempDir(), "")
	Expect(err).ToNot(HaveOccurred())
	defer os.RemoveAll(tempDir)
	nodeServer := createNodeServer(testNode)
	fakeMounter := mount.NewFakeMounter([]mount.MountPoint{})
	nodeServer.cfg.Mounter = fakeMounter
	_, err = nodeServer.NodePublishVolume(context.TODO(), &csi.NodePublishVolumeRequest{
		VolumeId:   "abcd",
		TargetPath: filepath.Join(tempDir, validVolId),
		Readonly:   true,
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{
					FsType: "ext4",
				},
			},
		},
	})
	Expect(err).ToNot(HaveOccurred())
	Expect(len(fakeMounter.GetLog())).To(Equal(1))
	mountAction := fakeMounter.GetLog()[0]
	Expect(mountAction.Action).To(Equal(mount.FakeActionMount))
	Expect(mountAction.Target).To(Equal(filepath.Join(tempDir, validVolId)))
	Expect(mountAction.Source).To(Equal("abcd"))
	Expect(mountAction.FSType).To(Equal("ext4"))
	Expect(len(fakeMounter.MountPoints)).To(Equal(1))
	mountPoint := fakeMounter.MountPoints[0]
	Expect(mountPoint.Opts).To(ContainElement("bind"))
	Expect(mountPoint.Opts).To(ContainElement("ro"))
}

func Test_NodePublishVolumeInValidMountPoint(t *testing.T) {
	RegisterTestingT(t)
	nodeServer := createNodeServer(testNode)
	fakeMounter := mount.NewFakeMounter([]mount.MountPoint{})
	fakeMounter.MountCheckErrors = make(map[string]error)
	fakeMounter.MountCheckErrors["/test"] = fmt.Errorf("likelyMountError")
	nodeServer.cfg.Mounter = fakeMounter
	_, err := nodeServer.NodePublishVolume(context.TODO(), &csi.NodePublishVolumeRequest{
		VolumeId:   "abcd",
		TargetPath: "/test",
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{
					FsType: "ext4",
				},
			},
		},
	})
	Expect(err).To(HaveOccurred())
	Expect(err.Error()).To(ContainSubstring("check target path"))
}

func Test_NodeGetCapabilities(t *testing.T) {
	RegisterTestingT(t)
	nodeServer := createNodeServer(testNode)
	resp, err := nodeServer.NodeGetCapabilities(context.TODO(), &csi.NodeGetCapabilitiesRequest{})
	Expect(err).ToNot(HaveOccurred())
	Expect(resp.Capabilities).ToNot(BeEmpty())
	Expect(resp.Capabilities).To(ContainElement(&csi.NodeServiceCapability{
		Type: &csi.NodeServiceCapability_Rpc{
			Rpc: &csi.NodeServiceCapability_RPC{
				Type: csi.NodeServiceCapability_RPC_VOLUME_CONDITION,
			},
		},
	}))
	Expect(resp.Capabilities).To(ContainElement(&csi.NodeServiceCapability{
		Type: &csi.NodeServiceCapability_Rpc{
			Rpc: &csi.NodeServiceCapability_RPC{
				Type: csi.NodeServiceCapability_RPC_GET_VOLUME_STATS,
			},
		},
	}))
}

func createNodeServer(nodeId string) *hostPathNode {
	config := Config{
		NodeID:  nodeId,
		Mounter: mount.NewFakeMounter([]mount.MountPoint{}),
	}
	return NewHostPathNode(&config)
}

// Override only Mount so publishing can fail without performing a real bind mount.
type publishFailureMounter struct {
	mount.Interface
	fail func(string) error
}

func (m publishFailureMounter) Mount(source, _, _ string, _ []string) error {
	return m.fail(source)
}

// Both publish failure paths must clean up through DeleteVolume and report cleanup failures.
func TestEphemeralPublishFailureCleanup(t *testing.T) {
	for _, stage := range []string{"quota", "mount"} {
		for _, cleanupFails := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/cleanupFails=%t", stage, cleanupFails), func(t *testing.T) {
				pool := t.TempDir()
				primary := status.Error(codes.ResourceExhausted, stage+" failed")
				oldQuota, oldRoot, oldStats := applyVolumeQuota, poolOnRootDisk, getPVStatsFunc
				t.Cleanup(func() { applyVolumeQuota, poolOnRootDisk, getPVStatsFunc = oldQuota, oldRoot, oldStats })
				poolOnRootDisk = func(string) bool { return false }
				getPVStatsFunc = func(string) (int64, int64, int64, int64, int64, int64, error) {
					return 100 << 20, 100 << 20, 0, 0, 0, 0, nil
				}
				fail := func(path string) error {
					if cleanupFails {
						// A non-directory makes shared cleanup fail without needing special permissions.
						if err := os.Remove(path); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(path, nil, 0600); err != nil {
							t.Fatal(err)
						}
					}
					return primary
				}
				applyVolumeQuota = func(path, _ string, _, _ int64) error {
					if stage == "quota" {
						return fail(path)
					}
					return nil
				}
				node := NewHostPathNode(&Config{
					DefaultStoragePoolName: legacyStoragePoolName,
					StoragePoolInfo:        map[string]StoragePoolInfo{legacyStoragePoolName: {Path: pool}},
					Mounter:                publishFailureMounter{Interface: mount.NewFakeMounter(nil), fail: fail},
				})
				request := &csi.NodePublishVolumeRequest{
					VolumeId:         "csi-failure",
					VolumeContext:    map[string]string{ephemeralContextKey: "true", enforceQuotaParam: "true", ephemeralSizeKey: "1Mi"},
					VolumeCapability: &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}},
				}
				err := node.mountVolume(filepath.Join(pool, "missing-target"), request)
				if !errors.Is(err, primary) {
					t.Fatalf("original failure was lost: %v", err)
				}
				if cleanupFails {
					if !strings.Contains(err.Error(), "failed to clean up ephemeral volume") || !strings.Contains(err.Error(), "not a directory") {
						t.Fatalf("cleanup failure was lost: %v", err)
					}
				} else if _, err := os.Stat(filepath.Join(pool, request.VolumeId)); !os.IsNotExist(err) {
					t.Fatalf("ephemeral directory was not removed: %v", err)
				}
			})
		}
	}
}
