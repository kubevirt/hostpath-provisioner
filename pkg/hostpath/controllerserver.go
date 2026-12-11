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
	"path/filepath"
	"strconv"
	"sync"

	"github.com/golang/protobuf/ptypes/wrappers"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"kubevirt.io/hostpath-provisioner/pkg/monitoring/metrics"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/klog/v2"
)

const (
	deviceID = "deviceID"
)

type hostPathController struct {
	csi.UnimplementedControllerServer
	cfg               *Config
	snapshotproviders map[string]SnapshotProvider
	snapMutex         sync.Mutex
}

func NewHostPathController(config *Config) *hostPathController {
	snapshotProviders := make(map[string]SnapshotProvider)
	for storagePool, storagePoolInfo := range config.StoragePoolInfo {
		if storagePoolInfo.SnapshotProvider == nil {
			continue
		}
		switch *storagePoolInfo.SnapshotProvider {
		case ReflinkProvider:
			snapshotProviders[storagePool] = &Reflink{
				path:       *storagePoolInfo.SnapshotPath,
				nodeName:   config.NodeID,
				sourcePath: storagePoolInfo.Path,
			}
		default:
			klog.Fatalf("Unsupported snapshot provider %s for storage pool %s", *storagePoolInfo.SnapshotProvider, storagePool)
		}
	}
	return &hostPathController{
		cfg:               config,
		snapshotproviders: snapshotProviders,
	}
}

func (hpc *hostPathController) validateCreateVolumeRequest(req *csi.CreateVolumeRequest) error {
	if req == nil {
		return status.Error(codes.InvalidArgument, "missing request")
	}
	// Check arguments
	if len(req.GetName()) == 0 {
		return status.Error(codes.InvalidArgument, "name missing in request")
	}
	caps := req.GetVolumeCapabilities()
	if caps == nil {
		return status.Error(codes.InvalidArgument, "volume capabilities missing in request")
	}
	// Keep a record of the requested access types.
	var accessTypeMount bool

	for _, cap := range caps {
		if cap.GetMount() != nil {
			accessTypeMount = true
		}
	}

	if !accessTypeMount {
		return status.Error(codes.InvalidArgument, "must have mount access type")
	}
	return nil
}

func (hpc *hostPathController) validateCreateVolumeRequestTopology(req *csi.CreateVolumeRequest) error {
	if req.AccessibilityRequirements != nil {
		for _, requisite := range req.AccessibilityRequirements.Requisite {
			if requisite.Segments[TopologyKeyNode] == hpc.cfg.NodeID {
				return nil
			}
		}
		for _, preferred := range req.AccessibilityRequirements.Preferred {
			if preferred.Segments[TopologyKeyNode] == hpc.cfg.NodeID {
				return nil
			}
		}
		return status.Error(codes.InvalidArgument, "not correct node")
	}
	return nil
}

func EnforceQuota(volPath, volID string, capacityBytes, poolCapacity int64) error {
	// A pool on the OS/root filesystem cannot safely be remounted with the
	// project-quota mount flags. Leave it unmodified and warn instead of
	// changing quota settings for the node's shared filesystem.
	klog.V(3).Info("Attempting to enforce quota")
	poolPath := filepath.Dir(volPath)
	if poolOnRootDisk(poolPath) {
		klog.Warningf("skipping quota for volume %s: pool %s is on the root disk", volID, poolPath)
		return nil
	}

	id, err := assignProjectID(volPath, volID, capacityBytes, poolCapacity)
	if err != nil {
		return err
	}

	// Confirm the directory kept its project ID before reporting success.
	actualID, err := getProjectID(volPath)
	if err != nil {
		return fmt.Errorf("failed to verify project ID for volume %s: %w", volID, err)
	}
	if actualID != id {
		return fmt.Errorf("failed to verify project ID for volume %s: got %d, expected %d", volID, actualID, id)
	}

	metrics.SetHPPVolQuotaBytes(volID, capacityBytes)
	return nil
}

func (hpc *hostPathController) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (resp *csi.CreateVolumeResponse, finalErr error) {
	if req != nil {
		klog.V(3).Infof("Create Volume Request: %+v", req)
	}

	if err := hpc.validateCreateVolumeRequest(req); err != nil {
		return nil, err
	}

	if err := hpc.validateCreateVolumeRequestTopology(req); err != nil {
		return nil, err
	}

	storagePoolName := getStoragePoolNameFromMap(req.GetParameters())
	poolInfo, ok := hpc.cfg.StoragePoolInfo[storagePoolName]
	if !ok {
		return nil, fmt.Errorf("unable to locate path for storage pool %s", storagePoolName)
	}
	hppDirPath := poolInfo.Path
	volPath := filepath.Join(hppDirPath, req.GetName())
	capacity, err := hpc.getVolumeDirCapacity(hppDirPath)
	if err != nil {
		return nil, err
	}
	// capacity is the pool's filesystem capacity and is used only for quota
	// admission. Report the requested PVC capacity in the CSI response.
	requestedCapacity := req.GetCapacityRange().GetRequiredBytes()
	// use limit if capacity request is 0
	limitRequested := req.GetCapacityRange().GetLimitBytes()
	if requestedCapacity == 0 {
		// With no required capacity, retain the existing behavior of allocating
		// the available pool capacity.
		if limitRequested == 0 {
			requestedCapacity = capacity
		} else {
			requestedCapacity = limitRequested
		}
	}
	topologies := []*csi.Topology{}

	// if the storage pool pvc is RWO, apply node affinity.
	if !hpc.cfg.StoragePoolInfo[storagePoolName].Shared {
		topologies = append(topologies, &csi.Topology{Segments: map[string]string{TopologyKeyNode: hpc.cfg.NodeID}})
	}

	createdVolume := false
	if exists, err := checkPathExist(volPath); err != nil {
		return nil, err
	} else if !exists {
		if err := CreateVolumeDirectory(hppDirPath, req.GetName()); err != nil {
			return nil, fmt.Errorf("failed to create volume %v: %w", req.GetName(), err)
		}
		klog.V(4).Infof("created volume %s at path %s", req.GetName(), filepath.Join(hppDirPath, req.GetName()))
		createdVolume = true
	}

	// Retry quota setup even when an earlier attempt already created the directory.
	if shouldEnforceQuota(req.GetParameters()) {
		if err := EnforceQuota(volPath, req.GetName(), requestedCapacity, capacity); err != nil {
			// Only remove a directory created by this attempt; existing data must survive retries.
			if createdVolume {
				if cleanupErr := DeleteVolume(hppDirPath, req.GetName()); cleanupErr != nil {
					return nil, errors.Join(err, fmt.Errorf("failed to clean up volume %s after quota failure: %w", req.GetName(), cleanupErr))
				}
			}
			return nil, err
		}
	}

	if req.GetVolumeContentSource() != nil {
		source := req.GetVolumeContentSource()
		switch source.Type.(type) {
		case *csi.VolumeContentSource_Snapshot:
			if snapshot := source.GetSnapshot(); snapshot != nil {
				var projectID uint32
				if shouldEnforceQuota(req.GetParameters()) && !poolOnRootDisk(hppDirPath) {
					// Keep the ID allocated to this PVC before copying snapshot contents.
					projectID, err = getProjectID(volPath)
					if err != nil {
						return nil, fmt.Errorf("failed to read destination project ID: %w", err)
					}
				}
				restoreErr := hpc.restoreFromSnapshot(snapshot.GetSnapshotId(), storagePoolName, req.GetName())
				if restoreErr == nil && projectID != 0 {
					restoreErr = setRestoredProjectID(volPath, projectID)
				}
				if restoreErr != nil {
					// Cleanup must never clear a source project copied onto the root directory.
					if projectID != 0 {
						if err := setProjectID(volPath, projectID); err != nil {
							return nil, errors.Join(restoreErr, fmt.Errorf("failed to restore destination project ID before cleanup; leaving volume for retry: %w", err))
						}
					}
					cleanupErr := DeleteVolume(hppDirPath, req.GetName())
					if cleanupErr != nil {
						return nil, errors.Join(restoreErr, fmt.Errorf("failed to delete restored volume %s: %w", req.GetName(), cleanupErr))
					}
					return nil, restoreErr
				}
			}
		}
	}
	return &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			VolumeId:           req.Name,
			CapacityBytes:      requestedCapacity,
			VolumeContext:      req.GetParameters(),
			ContentSource:      req.GetVolumeContentSource(),
			AccessibleTopology: topologies,
		},
	}, nil
}

// getVolumeDirCapacity returns the total available space in the directory where the volumes are being created because
// there is nothing stopping anyone from using more space than the requested because it is all shared storage.
func (hpc *hostPathController) getVolumeDirCapacity(path string) (int64, error) {
	_, capacity, _, _, _, _, err := getPVStatsFunc(path)
	if err != nil {
		return int64(0), status.Error(codes.Internal, fmt.Sprintf("Unable to determine capacity for volume %s: %v", filepath.Base(path), err))
	}
	capacity, _ = resource.NewQuantity(int64(roundDownCapacityPretty(capacity)), resource.BinarySI).AsInt64()
	return capacity, nil
}

func (hpc *hostPathController) validateDeleteVolumeRequest(req *csi.DeleteVolumeRequest) error {
	if req == nil {
		return status.Error(codes.InvalidArgument, "missing request")
	}
	// Check arguments
	if len(req.GetVolumeId()) == 0 {
		return status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	return nil
}

func (hpc *hostPathController) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	if err := hpc.validateDeleteVolumeRequest(req); err != nil {
		return nil, err
	}
	volumeDirs, err := hpc.getVolumeDirectories()
	if err != nil {
		return nil, err
	}
	volumePath := ""
	for _, volumeDir := range volumeDirs {
		if filepath.Base(volumeDir) == req.GetVolumeId() {
			volumePath = volumeDir
		}
	}
	if volumePath != "" {
		if err := DeleteVolume(filepath.Dir(volumePath), req.GetVolumeId()); err != nil {
			return nil, fmt.Errorf("failed to delete volume %s: %v", req.GetVolumeId(), err)
		}
		klog.V(4).Infof("volume %v successfully deleted", req.GetVolumeId())
	}

	return &csi.DeleteVolumeResponse{}, nil
}

func (hpc *hostPathController) ControllerGetCapabilities(ctx context.Context, req *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	return &csi.ControllerGetCapabilitiesResponse{
		Capabilities: hpc.getControllerServiceCapabilities(),
	}, nil
}

func (hpc *hostPathController) ValidateVolumeCapabilities(ctx context.Context, req *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	// Check arguments
	if len(req.GetVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "volume ID not provided")
	}
	if len(req.VolumeCapabilities) == 0 {
		return nil, status.Errorf(codes.InvalidArgument, "volumeCapabilities not provided for %s", req.VolumeId)
	}

	for _, cap := range req.GetVolumeCapabilities() {
		if cap.GetMount() == nil {
			return nil, status.Error(codes.InvalidArgument, "mount type is undefined")
		}
	}
	storagePoolName := getStoragePoolNameFromMap(req.GetParameters())
	if exists, err := checkPathExist(filepath.Join(hpc.cfg.StoragePoolInfo[storagePoolName].Path, req.GetVolumeId())); err != nil {
		return nil, err
	} else if !exists {
		return nil, status.Errorf(codes.NotFound, "volume %s not found", req.GetVolumeId())
	}

	return &csi.ValidateVolumeCapabilitiesResponse{
		Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
			VolumeContext:      req.GetVolumeContext(),
			VolumeCapabilities: req.GetVolumeCapabilities(),
			Parameters:         req.GetParameters(),
		},
	}, nil
}

func (hpc *hostPathController) ControllerPublishVolume(ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "ControllerPublishVolume is not supported")
}

func (hpc *hostPathController) ControllerUnpublishVolume(ctx context.Context, req *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "ControllerUnpublishVolume is not supported")
}

func (hpc *hostPathController) GetCapacity(ctx context.Context, req *csi.GetCapacityRequest) (*csi.GetCapacityResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "missing request")
	}
	storagePoolName := getStoragePoolNameFromMap(req.GetParameters())
	klog.V(3).Infof("Checking capacity for storage pool %s", storagePoolName)
	if _, ok := hpc.cfg.StoragePoolInfo[storagePoolName]; !ok {
		return nil, fmt.Errorf("unable to locate path for storage pool %s", storagePoolName)
	}
	reserveQuota := shouldEnforceQuota(req.GetParameters())
	available, capacity, _, _, _, _, err := getPoolStats(hpc.cfg.StoragePoolInfo[storagePoolName].Path, reserveQuota)
	if err != nil {
		return nil, err
	}
	maximumVolumeSize := capacity
	if reserveQuota {
		// The largest new volume is limited by unreserved pool capacity.
		maximumVolumeSize = available
	}
	return &csi.GetCapacityResponse{
		// Advertise space still available for new volumes, after quota reservations.
		AvailableCapacity: available,
		MaximumVolumeSize: &wrappers.Int64Value{Value: maximumVolumeSize},
		MinimumVolumeSize: &wrappers.Int64Value{Value: 0},
	}, nil
}

func (hpc *hostPathController) getVolumeDirectories() ([]string, error) {
	return getStoragePoolDataDirectories(hpc.cfg.StoragePoolInfo)
}

func (hpc *hostPathController) validateListVolumesRequest(req *csi.ListVolumesRequest) error {
	if req == nil {
		return status.Error(codes.InvalidArgument, "missing request")
	}
	if req.MaxEntries < 0 {
		return status.Error(codes.InvalidArgument, "maxEntries < 0")
	}
	return nil
}

func (hpc *hostPathController) ListVolumes(ctx context.Context, req *csi.ListVolumesRequest) (*csi.ListVolumesResponse, error) {
	if err := hpc.validateListVolumesRequest(req); err != nil {
		return nil, err
	}

	volumeRes := &csi.ListVolumesResponse{
		Entries: []*csi.ListVolumesResponse_Entry{},
	}

	capacityMap := make(map[string]int64)
	for _, info := range hpc.cfg.StoragePoolInfo {
		capacity, err := hpc.getVolumeDirCapacity(info.Path)
		if err != nil {
			return nil, err
		}
		capacityMap[info.Path] = capacity
	}

	volumeDirs, err := hpc.getVolumeDirectories()
	if err != nil {
		return nil, err
	}

	if req.StartingToken != "" {
		_, err = strconv.ParseUint(req.StartingToken, 10, 32)
		if err != nil {
			return nil, status.Error(codes.Aborted, "the type of startingToken should be integer")
		}
	}

	if len(volumeDirs) > 0 {
		if req.StartingToken == "" {
			req.StartingToken = filepath.Base(volumeDirs[0])
		}

		volumesLength := int64(len(volumeDirs))
		maxLength := int64(req.MaxEntries)
		if maxLength == 0 {
			maxLength = volumesLength
		}
		start := IndexOfStartingToken(req.StartingToken, volumeDirs)
		if start == -1 {
			return nil, status.Errorf(codes.InvalidArgument, "volume %s not found", req.StartingToken)
		}

		end := int64(start) + maxLength

		if end > volumesLength {
			end = volumesLength
		}

		for _, volumeId := range volumeDirs[start:end] {
			healthy, msg := doHealthCheckInControllerSide(volumeId)
			klog.V(3).Infof("Healthy state: %s Volume: %t", volumeId, healthy)
			volumeRes.Entries = append(volumeRes.Entries, &csi.ListVolumesResponse_Entry{
				Volume: &csi.Volume{
					VolumeId:      filepath.Base(volumeId),
					CapacityBytes: capacityMap[filepath.Dir(volumeId)],
				},
				Status: &csi.ListVolumesResponse_VolumeStatus{
					PublishedNodeIds: []string{hpc.cfg.NodeID},
					VolumeCondition: &csi.VolumeCondition{
						Abnormal: !healthy,
						Message:  msg,
					},
				},
			})
		}
		if end < volumesLength-1 {
			volumeRes.NextToken = filepath.Base(volumeDirs[end])
		}
	} else {
		if req.StartingToken != "" {
			return nil, status.Errorf(codes.Aborted, "volume %s not found", req.StartingToken)
		}
	}
	return volumeRes, nil
}

func (hpc *hostPathController) ControllerGetVolume(ctx context.Context, req *csi.ControllerGetVolumeRequest) (*csi.ControllerGetVolumeResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "missing request")
	}
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume ID not provided")
	}

	capacityMap := make(map[string]int64)
	for _, info := range hpc.cfg.StoragePoolInfo {
		capacity, err := hpc.getVolumeDirCapacity(info.Path)
		if err != nil {
			return nil, err
		}
		capacityMap[info.Path] = capacity
	}
	volumeDirs, err := hpc.getVolumeDirectories()
	if err != nil {
		return nil, err
	}
	volumePath := ""
	for _, volumeDir := range volumeDirs {
		if filepath.Base(volumeDir) == req.GetVolumeId() {
			volumePath = volumeDir
		}
	}

	if volumePath == "" {
		return nil, status.Errorf(codes.NotFound, "volume %s not found", req.GetVolumeId())
	}
	healthy, msg := doHealthCheckInControllerSide(volumePath)
	klog.V(3).Infof("Healthy state: %s Volume: %t", req.GetVolumeId(), healthy)
	return &csi.ControllerGetVolumeResponse{
		Volume: &csi.Volume{
			VolumeId:      req.GetVolumeId(),
			CapacityBytes: capacityMap[filepath.Dir(volumePath)],
		},
		Status: &csi.ControllerGetVolumeResponse_VolumeStatus{
			PublishedNodeIds: []string{hpc.cfg.NodeID},
			VolumeCondition: &csi.VolumeCondition{
				Abnormal: !healthy,
				Message:  msg,
			},
		},
	}, nil
}

func (hpc *hostPathController) validateCreateSnapshotRequest(req *csi.CreateSnapshotRequest) error {
	if req == nil {
		return status.Error(codes.InvalidArgument, "missing snapshot request")
	}
	if len(req.GetName()) == 0 {
		return status.Error(codes.InvalidArgument, "name missing in snapshot request")
	}
	if len(req.GetSourceVolumeId()) == 0 {
		return status.Error(codes.InvalidArgument, "source volume id missing in snapshot request")
	}
	return nil
}

func (hpc *hostPathController) CreateSnapshot(ctx context.Context, req *csi.CreateSnapshotRequest) (*csi.CreateSnapshotResponse, error) {
	if err := hpc.validateCreateSnapshotRequest(req); err != nil {
		return nil, err
	}
	storagePoolName := getStoragePoolNameFromMap(req.GetParameters())
	if _, ok := hpc.cfg.StoragePoolInfo[storagePoolName]; !ok {
		return nil, fmt.Errorf("unable to locate volumesnapshot path for storage pool %s", storagePoolName)
	}
	if hpc.cfg.StoragePoolInfo[storagePoolName].SnapshotPath == nil {
		return nil, fmt.Errorf("volumesnapshot path not set for storage pool %s", storagePoolName)
	}
	if hpc.snapshotproviders[storagePoolName] == nil {
		return nil, fmt.Errorf("snapshot provider not set for storage pool %s", storagePoolName)
	}
	hpc.snapMutex.Lock()
	defer hpc.snapMutex.Unlock()
	if exists, err := checkPathExist(*hpc.cfg.StoragePoolInfo[storagePoolName].SnapshotPath); err != nil {
		return nil, err
	} else if !exists {
		if err := hpc.snapshotproviders[storagePoolName].Initialize(); err != nil {
			return nil, fmt.Errorf("failed to initialize snapshot storage pool %v", err)
		}
		klog.V(4).Info("Initialized snapshot provider")
	}
	// Check if a snapshot with the id already exists.
	snapshot, err := hpc.snapshotproviders[storagePoolName].GetSnapshotById(req.GetName())
	if err != nil {
		return nil, fmt.Errorf("getsnapshot by id failed, %v", err)
	}
	if snapshot != nil {
		// Snapshot already exists, check if the source volumes match.
		if snapshot.GetSourceVolumeId() == req.GetSourceVolumeId() {
			return &csi.CreateSnapshotResponse{
				Snapshot: snapshot,
			}, err
		} else {
			return nil, status.Errorf(codes.AlreadyExists, "snapshot with the same name: %s but with different SourceVolumeId already exist", req.GetName())
		}
	}
	// Snapshot not found, create it.
	snapshot, err = hpc.snapshotproviders[storagePoolName].CreateSnapshot(req.GetName(), req.GetSourceVolumeId())
	if err != nil {
		return nil, err
	}
	return &csi.CreateSnapshotResponse{
		Snapshot: snapshot,
	}, err
}

func (hpc *hostPathController) DeleteSnapshot(ctx context.Context, req *csi.DeleteSnapshotRequest) (*csi.DeleteSnapshotResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "missing request")
	}
	if len(req.GetSnapshotId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "snapshot id missing in request")
	}
	hpc.snapMutex.Lock()
	defer hpc.snapMutex.Unlock()
	for _, snapshotProvider := range hpc.snapshotproviders {
		if err := snapshotProvider.DeleteSnapshot(req.GetSnapshotId()); err != nil {
			return nil, err
		}
	}
	return &csi.DeleteSnapshotResponse{}, nil
}

func (hpc *hostPathController) ListSnapshots(ctx context.Context, req *csi.ListSnapshotsRequest) (*csi.ListSnapshotsResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "missing request")
	}
	hpc.snapMutex.Lock()
	defer hpc.snapMutex.Unlock()

	var snapshots []csi.Snapshot
	for _, snapshotProvider := range hpc.snapshotproviders {
		if err := snapshotProvider.Initialize(); err != nil {
			return nil, fmt.Errorf("failed to initialize snapshot storage pool %v", err)
		}
		if len(req.GetSnapshotId()) != 0 {
			snapshot, err := snapshotProvider.GetSnapshotById(req.GetSnapshotId())
			if err != nil {
				return nil, err
			}
			if snapshot != nil {
				snapshots = append(snapshots, *snapshot)
			}
		} else if len(req.GetSourceVolumeId()) != 0 {
			snapshotsByVolume, err := snapshotProvider.GetSnapshotsByVolumeSourceId(req.GetSourceVolumeId())
			if err != nil {
				return nil, err
			}
			snapshots = append(snapshots, snapshotsByVolume...)
		} else {
			allProviderSnapshots, err := snapshotProvider.GetAllSnapshots()
			if err != nil {
				return nil, err
			}
			snapshots = append(snapshots, allProviderSnapshots...)
		}
	}
	snapshotRes := &csi.ListSnapshotsResponse{}
	if len(snapshots) > 0 {
		snapshotRes.Entries = []*csi.ListSnapshotsResponse_Entry{}
		if req.StartingToken == "" || req.StartingToken == "0" {
			req.StartingToken = "1"
		}

		snapshotLength := int64(len(snapshots))
		maxLength := int64(req.MaxEntries)
		if maxLength == 0 {
			maxLength = snapshotLength
		}
		start, err := strconv.ParseUint(req.StartingToken, 10, 32)
		if err != nil {
			return nil, status.Error(codes.Aborted, "the type of startingToken should be integer")
		}
		start = start - 1
		end := int64(start) + maxLength

		if end > snapshotLength {
			end = snapshotLength
		}

		for _, val := range snapshots[start:end] {
			snapshotRes.Entries = append(snapshotRes.Entries, &csi.ListSnapshotsResponse_Entry{
				Snapshot: &val,
			})
		}
		if end < snapshotLength-1 {
			snapshotRes.NextToken = strconv.FormatInt(end+1, 10)
		}
	} else {
		if req.StartingToken != "" {
			return nil, status.Errorf(codes.Aborted, "snapshot %s not found", req.StartingToken)
		}
	}

	return snapshotRes, nil
}

func (hpc *hostPathController) restoreFromSnapshot(snapshotId, storagePoolName, targetVolume string) error {
	hpc.snapMutex.Lock()
	defer hpc.snapMutex.Unlock()

	if _, ok := hpc.snapshotproviders[storagePoolName]; !ok {
		return fmt.Errorf("unable to restore snapshot because unable to locate snapshot provider for storage pool %s", storagePoolName)
	}
	targetPath := filepath.Join(hpc.cfg.StoragePoolInfo[storagePoolName].Path, targetVolume)
	return hpc.snapshotproviders[storagePoolName].RestoreSnapshot(snapshotId, targetPath)
}

func (hpc *hostPathController) ControllerExpandVolume(ctx context.Context, req *csi.ControllerExpandVolumeRequest) (*csi.ControllerExpandVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "controllerExpandVolume is not supported")
}

// ControllerModifyVolume implements csi.ControllerServer.
func (*hostPathController) ControllerModifyVolume(context.Context, *csi.ControllerModifyVolumeRequest) (*csi.ControllerModifyVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "controllerModifyVolume is not supported")
}

func (hpc *hostPathController) getControllerServiceCapabilities() []*csi.ControllerServiceCapability {
	cl := []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_GET_VOLUME,
		csi.ControllerServiceCapability_RPC_GET_CAPACITY,
		csi.ControllerServiceCapability_RPC_LIST_VOLUMES,
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
		csi.ControllerServiceCapability_RPC_LIST_SNAPSHOTS,
		csi.ControllerServiceCapability_RPC_VOLUME_CONDITION,
	}

	var csc []*csi.ControllerServiceCapability

	for _, cap := range cl {
		csc = append(csc, &csi.ControllerServiceCapability{
			Type: &csi.ControllerServiceCapability_Rpc{
				Rpc: &csi.ControllerServiceCapability_RPC{
					Type: cap,
				},
			},
		})
	}
	return csc
}
