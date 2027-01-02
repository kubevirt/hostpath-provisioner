package hostpath

import (
	"testing"

	. "github.com/onsi/gomega"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

func Test_validateNodePublishRequest_RejectsPathElementVolumeId(t *testing.T) {
	RegisterTestingT(t)
	node := &hostPathNode{}

	err := node.validateNodePublishRequest(&csi.NodePublishVolumeRequest{
		VolumeId:   "../escaped-volume",
		TargetPath: "/target",
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			},
		},
	})
	Expect(err).To(HaveOccurred())
}
