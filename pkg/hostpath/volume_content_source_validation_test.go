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
	"testing"

	. "github.com/onsi/gomega"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

func Test_validateCreateVolumeRequest_RejectsContentSourceSnapshotId(t *testing.T) {
	RegisterTestingT(t)
	controller := createControllerServer("")

	caps := []*csi.VolumeCapability{{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
		AccessMode: &csi.VolumeCapability_AccessMode{
			Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		},
	}}

	t.Run("snapshot source id escaping the snapshot directory", func(t *testing.T) {
		err := controller.validateCreateVolumeRequest(&csi.CreateVolumeRequest{
			Name:               "volume-id",
			VolumeCapabilities: caps,
			VolumeContentSource: &csi.VolumeContentSource{
				Type: &csi.VolumeContentSource_Snapshot{
					Snapshot: &csi.VolumeContentSource_SnapshotSource{
						SnapshotId: "../escaped-snapshot",
					},
				},
			},
		})
		Expect(err).To(HaveOccurred())
	})

	t.Run("valid snapshot source id", func(t *testing.T) {
		err := controller.validateCreateVolumeRequest(&csi.CreateVolumeRequest{
			Name:               "volume-id",
			VolumeCapabilities: caps,
			VolumeContentSource: &csi.VolumeContentSource{
				Type: &csi.VolumeContentSource_Snapshot{
					Snapshot: &csi.VolumeContentSource_SnapshotSource{
						SnapshotId: "snapshot-id",
					},
				},
			},
		})
		Expect(err).ToNot(HaveOccurred())
	})
}
