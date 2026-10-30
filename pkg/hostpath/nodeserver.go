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

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/klog/v2"
	"k8s.io/utils/mount"
)

const (
	TopologyKeyNode     = "topology.hostpath.csi/node"
	ephemeralContextKey = "csi.storage.k8s.io/ephemeral"
	// size is a CSI volume attribute on inline ephemeral volumes, for example "1Gi".
	ephemeralSizeKey = "size"
)

// Tests can replace quota operations and the root-filesystem check.
var (
	applyVolumeQuota = EnforceQuota
	poolOnRootDisk   = checkVolumePathSharedWithOS
	// ProjectQuotaStatsFunc can be replaced by tests that run without project quotas.
	ProjectQuotaStatsFunc = projectQuotaStatsBytes
)

type hostPathNode struct {
	csi.UnimplementedNodeServer
	cfg *Config
}

func NewHostPathNode(config *Config) *hostPathNode {
	return &hostPathNode{
		cfg: config,
	}
}

func (hpn *hostPathNode) validateRequestCapabilties(req *csi.NodePublishVolumeRequest) error {
	if req == nil {
		return status.Error(codes.InvalidArgument, "missing request")
	}
	// Check ID and targetPath
	if len(req.GetVolumeId()) == 0 {
		return status.Error(codes.InvalidArgument, "volume ID not provided")
	}
	if req.GetTargetPath() == "" {
		return status.Error(codes.InvalidArgument, "target path not provided")
	}
	if req.GetVolumeCapability() == nil {
		return status.Error(codes.InvalidArgument, "volume capability not provided")
	}
	return nil
}

// validateNodePublishRequest validates that the request contains all the required elements.
func (hpn *hostPathNode) validateNodePublishRequest(req *csi.NodePublishVolumeRequest) error {
	if err := hpn.validateRequestCapabilties(req); err != nil {
		return err
	}

	if req.GetVolumeCapability().GetBlock() != nil {
		return status.Error(codes.InvalidArgument, "cannot publish a non-block volume as block volume")
	}
	if req.GetVolumeCapability().GetMount() == nil {
		return status.Error(codes.InvalidArgument, "can only publish a non-block volume")
	}

	return nil
}

func (hpn *hostPathNode) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	if req != nil {
		klog.V(3).Infof("Node Publish Request: %+v", req)
	}
	if err := hpn.validateNodePublishRequest(req); err != nil {
		return nil, err
	}

	targetPath := req.GetTargetPath()

	if canMnt, err := hpn.canMountVolume(targetPath); err != nil {
		return nil, err
	} else if !canMnt {
		klog.V(3).Infof("Cannot mount to target path: %s", targetPath)
		return &csi.NodePublishVolumeResponse{}, nil
	}

	if err := hpn.mountVolume(targetPath, req); err != nil {
		return nil, err
	}

	return &csi.NodePublishVolumeResponse{}, nil
}

func (hpn *hostPathNode) canMountVolume(targetPath string) (bool, error) {
	notMnt, err := mount.IsNotMountPoint(hpn.cfg.Mounter, targetPath)
	if err != nil {
		if os.IsNotExist(err) {
			if err = os.Mkdir(targetPath, 0750); err != nil {
				return false, fmt.Errorf("create target path: %w", err)
			}
			notMnt = true
		} else {
			return false, fmt.Errorf("check target path: %w", err)
		}
	}

	return notMnt, nil
}

func (hpn *hostPathNode) mountVolume(targetPath string, req *csi.NodePublishVolumeRequest) error {
	fsType := req.GetVolumeCapability().GetMount().GetFsType()

	deviceId := ""
	if req.GetPublishContext() != nil {
		deviceId = req.GetPublishContext()[deviceID]
	}

	readOnly := req.GetReadonly()
	volumeId := req.GetVolumeId()

	klog.V(4).Infof("target %v\nfstype %v\ndevice %v\nreadonly %v\nvolumeId %v\nattributes %v\nmountflags %v\n",
		targetPath, fsType, deviceId, readOnly, volumeId, req.GetVolumeContext(), req.GetVolumeCapability().GetMount().GetMountFlags())

	options := []string{"bind"}
	if readOnly {
		options = append(options, "ro")
	}
	storagePoolName := getStoragePoolNameFromMap(req.GetVolumeContext())

	mounter := hpn.cfg.Mounter
	path := ""
	if isEphemeralVolumeRequest(req) {
		path = hpn.getEphemeralVolumePath(storagePoolName, volumeId)
		if err := CreateVolumeDirectory(filepath.Dir(path), volumeId); err != nil {
			return fmt.Errorf("failed to create ephemeral volume %v: %w", volumeId, err)
		}
		// Ephemeral volumes skip CreateVolume, so quota is applied here and defaults to on.
		if err := hpn.enforceEphemeralQuota(path, volumeId, req.GetVolumeContext()); err != nil {
			// Use normal volume deletion so a partly applied quota is cleared too.
			if cleanupErr := DeleteVolume(filepath.Dir(path), volumeId); cleanupErr != nil {
				return errors.Join(err, fmt.Errorf("failed to clean up ephemeral volume %s after quota failure: %w", volumeId, cleanupErr))
			}
			klog.Errorf("unable to enforce quota for ephemeral volume: %s", err)
			return err
		}
	} else {
		path = filepath.Join(hpn.cfg.StoragePoolInfo[storagePoolName].Path, volumeId)
	}

	if err := mounter.Mount(path, targetPath, fsType, options); err != nil {
		mountErr := fmt.Errorf("failed to mount device %s at %s: %w", path, targetPath, err)
		if _, statErr := os.Stat(targetPath); statErr != nil {
			mountErr = errors.Join(mountErr, fmt.Errorf("failed to inspect mount target %s: %w", targetPath, statErr))
		}
		if isEphemeralVolumeRequest(req) {
			// A mount failure must release the ephemeral volume's quota as well.
			if cleanupErr := DeleteVolume(filepath.Dir(path), volumeId); cleanupErr != nil {
				return errors.Join(mountErr, fmt.Errorf("failed to clean up ephemeral volume %s after mount failure: %w", volumeId, cleanupErr))
			}
		}

		return mountErr
	}
	return nil
}

func isEphemeralVolumeRequest(req *csi.NodePublishVolumeRequest) bool {
	return req.GetVolumeContext()[ephemeralContextKey] == "true"
}

// enforceEphemeralQuota applies a project quota only when the pod sets
// enforceQuota=true and the pool directory is not on the root disk.
func (hpn *hostPathNode) enforceEphemeralQuota(volPath, volID string, volCtx map[string]string) error {
	if !shouldEnforceQuota(volCtx) {
		return nil
	}
	poolPath := filepath.Dir(volPath)
	if poolOnRootDisk(poolPath) {
		klog.Warningf("skipping quota for ephemeral volume %s: pool %s is on the root disk", volID, poolPath)
		return nil
	}
	requested, err := ephemeralCapacityBytes(volCtx)
	if err != nil {
		return err
	}
	_, poolCapacity, _, _, _, _, err := getPVStatsFunc(poolPath)
	if err != nil {
		return status.Errorf(codes.Internal, "unable to determine pool capacity for %s: %v", poolPath, err)
	}
	klog.Infof("Attempting to enforce quota for ephemeral volume %s", volID)
	return applyVolumeQuota(volPath, volID, requested, poolCapacity)
}

// ephemeralCapacityBytes reads the pod volume attribute "size" (for example "1Gi").
func ephemeralCapacityBytes(volCtx map[string]string) (int64, error) {
	raw := volCtx[ephemeralSizeKey]
	if raw == "" {
		return 0, status.Error(codes.InvalidArgument, `ephemeral volume requires volume attribute "size"`)
	}
	quantity, err := resource.ParseQuantity(raw)
	if err != nil {
		return 0, status.Errorf(codes.InvalidArgument, "invalid ephemeral size %q: %v", raw, err)
	}
	return quantity.Value(), nil
}

func isEphemeralVolumeId(volumeId string) bool {
	return strings.HasPrefix(volumeId, "csi")
}

func (hpn *hostPathNode) getEphemeralVolumePath(storagePoolName, volumeId string) string {
	storagePoolPath := hpn.cfg.StoragePoolInfo[storagePoolName].Path
	if len(storagePoolPath) == 0 {
		storagePoolPath = hpn.cfg.StoragePoolInfo[hpn.cfg.DefaultStoragePoolName].Path
	}
	return filepath.Join(storagePoolPath, volumeId)
}

func (hpn *hostPathNode) validateNodeUnpublishRequest(req *csi.NodeUnpublishVolumeRequest) error {
	// Check arguments
	if len(req.GetVolumeId()) == 0 {
		return status.Error(codes.InvalidArgument, "volume ID not provided")
	}
	if len(req.GetTargetPath()) == 0 {
		return status.Error(codes.InvalidArgument, "target path not provided")
	}
	return nil
}

func (hpn *hostPathNode) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	if req != nil {
		klog.V(3).Infof("Node Unpublish Request: %+v", req)
	}
	if err := hpn.validateNodeUnpublishRequest(req); err != nil {
		return nil, err
	}
	targetPath := req.GetTargetPath()

	klog.V(3).Infof("Unmounting path: %s", targetPath)
	// Unmount only if the target path is really a mount point.
	if notMnt, err := mount.IsNotMountPoint(hpn.cfg.Mounter, targetPath); err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("check target path: %w", err)
		}
	} else if !notMnt {
		klog.V(4).Info("Mount point")
		// Unmounting the image or filesystem.
		err = hpn.cfg.Mounter.Unmount(targetPath)
		if err != nil {
			return nil, fmt.Errorf("unmount target path: %w", err)
		}
	}
	klog.V(4).Infof("Deleting mount point: %s", targetPath)
	// Delete the mount point.
	// Does not return error for non-existent path, repeated calls OK for idempotency.
	if err := os.RemoveAll(targetPath); err != nil {
		return nil, fmt.Errorf("remove target path: %w", err)
	}
	klog.V(4).Infof("hostpath: volume %s has been unpublished.", targetPath)
	if isEphemeralVolumeId(req.GetVolumeId()) {
		if err := hpn.removeEphemeralPath(req.GetVolumeId()); err != nil {
			return nil, fmt.Errorf("failed to delete ephemeral volume: %s, %v", req.GetVolumeId(), err)
		}
	}
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

func (hpn *hostPathNode) removeEphemeralPath(volumeId string) error {
	volumeDirs, err := hpn.getVolumeDirectories()
	if err != nil {
		return err
	}
	volumePath := ""
	for _, volumeDir := range volumeDirs {
		if filepath.Base(volumeDir) == volumeId {
			volumePath = volumeDir
		}
	}
	if volumePath != "" {
		if err := DeleteVolume(filepath.Dir(volumePath), volumeId); err != nil {
			return fmt.Errorf("failed to delete ephemeral volume %s: %v", volumeId, err)
		}
		klog.V(4).Infof("ephemeral volume %v successfully deleted", volumeId)
	}
	return nil
}

func (hpn *hostPathNode) getVolumeDirectories() ([]string, error) {
	return getStoragePoolDataDirectories(hpn.cfg.StoragePoolInfo)
}

func (hpn *hostPathNode) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "NodeStageVolume is not supported")
}

func (hpn *hostPathNode) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "NodeUnstageVolume is not supported")
}

func (hpn *hostPathNode) NodeGetInfo(ctx context.Context, req *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	resp := &csi.NodeGetInfoResponse{
		NodeId: hpn.cfg.NodeID,
	}

	resp.AccessibleTopology = &csi.Topology{
		Segments: map[string]string{TopologyKeyNode: hpn.cfg.NodeID},
	}

	return resp, nil
}

func (hpn *hostPathNode) NodeGetCapabilities(ctx context.Context, req *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	caps := []*csi.NodeServiceCapability{
		{
			Type: &csi.NodeServiceCapability_Rpc{
				Rpc: &csi.NodeServiceCapability_RPC{
					Type: csi.NodeServiceCapability_RPC_VOLUME_CONDITION,
				},
			},
		},
		{
			Type: &csi.NodeServiceCapability_Rpc{
				Rpc: &csi.NodeServiceCapability_RPC{
					Type: csi.NodeServiceCapability_RPC_GET_VOLUME_STATS,
				},
			},
		},
	}

	return &csi.NodeGetCapabilitiesResponse{Capabilities: caps}, nil
}

func (hpn *hostPathNode) validateNodeGetVolumeStatsRequest(req *csi.NodeGetVolumeStatsRequest) error {
	if len(req.GetVolumeId()) == 0 {
		return status.Error(codes.InvalidArgument, "volume ID not provided")
	}
	if len(req.GetVolumePath()) == 0 {
		return status.Error(codes.InvalidArgument, "volume path not provided")
	}
	return nil
}

func (hpn *hostPathNode) NodeGetVolumeStats(ctx context.Context, req *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {
	if err := hpn.validateNodeGetVolumeStatsRequest(req); err != nil {
		return nil, err
	}
	klog.V(3).Infof("Node Get Volume Stats Request: %+v", req)

	if _, err := os.Stat(req.GetVolumePath()); err != nil {
		return nil, status.Errorf(codes.NotFound, "Could not get file information from %s: %+v", req.GetVolumePath(), err)
	}

	healthy, msg := doHealthCheckInNodeSide(req.GetVolumePath())
	klog.V(3).Infof("Healthy state: %+v Volume: %+v", req.GetVolumeId(), healthy)
	if !healthy {
		klog.V(1).Infof("Volume %s not healthy: %s", req.GetVolumeId(), msg)
	}
	available, capacity, used, inodes, inodesFree, inodesUsed, err := getPVStatsFunc(req.GetVolumePath())
	if err != nil {
		return nil, fmt.Errorf("get volume stats failed: %w", err)
	}

	// statfs reports the entire backing filesystem. NodeGetVolumeStats does not
	// carry VolumeContext, so find the backing PVC directory by its ID under the
	// configured pools. When it has a project quota, report that limit and usage.
	if volPath, ok := hpn.volumeBackingPath(req.GetVolumeId()); ok &&
		!poolOnRootDisk(filepath.Dir(volPath)) {
		quotaUsed, quotaHardLimit, err := ProjectQuotaStatsFunc(volPath)
		if err != nil {
			return nil, fmt.Errorf("get project quota stats for volume %s: %w", req.GetVolumeId(), err)
		}
		if quotaHardLimit > 0 {
			used = quotaUsed
			capacity = quotaHardLimit
			available = quotaHardLimit - quotaUsed
			if available < 0 {
				available = 0
			}
		}
	}

	klog.V(3).Infof("Capacity: %+v Used: %+v Available: %+v Inodes: %+v Free inodes: %+v Used inodes: %+v", capacity, used, available, inodes, inodesFree, inodesUsed)
	return &csi.NodeGetVolumeStatsResponse{
		Usage: []*csi.VolumeUsage{
			{
				Available: available,
				Used:      used,
				Total:     capacity,
				Unit:      csi.VolumeUsage_BYTES,
			}, {
				Available: inodesFree,
				Used:      inodesUsed,
				Total:     inodes,
				Unit:      csi.VolumeUsage_INODES,
			},
		},
		VolumeCondition: &csi.VolumeCondition{
			Abnormal: !healthy,
			Message:  msg,
		},
	}, nil
}

// volumeBackingPath finds volID under one of this node's configured storage
// pools. NodeGetVolumeStats only receives the kubelet mount path, not the pool.
func (hpn *hostPathNode) volumeBackingPath(volID string) (string, bool) {
	for _, pool := range hpn.cfg.StoragePoolInfo {
		path := filepath.Join(pool.Path, volID)
		if _, err := os.Stat(path); err == nil {
			return path, true
		}
	}
	return "", false
}

// NodeExpandVolume is only implemented so the driver can be used for e2e testing.
func (hpn *hostPathNode) NodeExpandVolume(ctx context.Context, req *csi.NodeExpandVolumeRequest) (*csi.NodeExpandVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "NodeExpandVolume is not supported")
}
