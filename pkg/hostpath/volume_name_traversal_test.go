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
	"os"
	"path/filepath"
	"testing"

	. "github.com/onsi/gomega"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

func mountCaps() []*csi.VolumeCapability {
	return []*csi.VolumeCapability{{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
		AccessMode: &csi.VolumeCapability_AccessMode{
			Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		},
	}}
}

func Test_CreateVolume_RejectsNameEscapingPool(t *testing.T) {
	RegisterTestingT(t)

	baseDir := t.TempDir()
	poolDir := filepath.Join(baseDir, "pool")
	Expect(os.MkdirAll(poolDir, 0777)).To(Succeed())

	controller := createControllerServer(poolDir)

	_, err := controller.CreateVolume(context.TODO(), &csi.CreateVolumeRequest{
		Name:               "../escaped",
		VolumeCapabilities: mountCaps(),
	})

	Expect(err).To(HaveOccurred())
	Expect(filepath.Join(baseDir, "escaped")).NotTo(BeADirectory())
}
