/*
Copyright 2024 The hostpath provisioner Authors.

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
package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	hostpathprovisionerv1 "kubevirt.io/hostpath-provisioner-operator/pkg/apis/hostpathprovisioner/v1beta1"
)

const remountDriverContainer = "hostpath-provisioner"

// Save the original filesystem identity and options before deliberately unmounting it.
// The remounted path must expose the same filesystem directory and quota settings.
type poolRemountInfo struct {
	Device  string `json:"maj:min"` // Backing filesystem's device number.
	Root    string `json:"fsroot"`  // Directory exposed from inside that filesystem.
	FSType  string `json:"fstype"`
	Options string `json:"options"`
}

// Host commands must enter the node's mount namespace; chroot alone still sees container mounts.
func execPoolRemountCommand(pod, container string, host bool, command ...string) (string, error) {
	args := []string{"exec", "-n", hppNamespace, pod, "-c", container, "--"}
	if host {
		args = append(args, "/usr/bin/nsenter", "--mount=/host/proc/1/ns/mnt",
			"--root=/host/proc/1/root", "--wd=/host/proc/1/root", "--")
	}
	return RunKubeCtlCommand(append(args, command...)...)
}

// An exact mountpoint and device identity prevent a bare directory on the node root from passing.
func readPoolRemountInfo(pod, container, path string, host bool) (poolRemountInfo, error) {
	out, err := execPoolRemountCommand(pod, container, host,
		"/usr/bin/findmnt", "--json", "--mountpoint", path,
		"--output", "MAJ:MIN,FSROOT,FSTYPE,OPTIONS")
	if err != nil {
		return poolRemountInfo{}, fmt.Errorf("failed to inspect mount %s in %s: %w", path, pod, err)
	}
	var result struct {
		Filesystems []poolRemountInfo `json:"filesystems"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		return poolRemountInfo{}, fmt.Errorf("failed to parse findmnt output %q: %w", out, err)
	}
	if len(result.Filesystems) != 1 {
		return poolRemountInfo{}, fmt.Errorf("expected one mount at %s, got %q", path, out)
	}
	return result.Filesystems[0], nil
}

// Accept a remount only if it exposes the same filesystem directory and still enforces quotas.
func poolRemountMatches(actual, expected poolRemountInfo) error {
	if actual.Device != expected.Device || actual.Root != expected.Root || actual.FSType != expected.FSType {
		return fmt.Errorf("mount identity changed: got device=%s root=%s fs=%s, expected device=%s root=%s fs=%s",
			actual.Device, actual.Root, actual.FSType, expected.Device, expected.Root, expected.FSType)
	}
	return requirePoolRemountQuotaFlags(actual)
}

// Require enforcement, both before and after the unmount fault.
func requirePoolRemountQuotaFlags(info poolRemountInfo) error {
	for _, option := range strings.Split(info.Options, ",") {
		if option == "prjquota" || option == "pquota" {
			return nil
		}
	}
	return fmt.Errorf("pool mount is missing project quota flags: %s", info.Options)
}

// Pick a ready pod, optionally on a particular node, before inspecting its mount namespace.
func readyPoolRemountPod(ctx context.Context, t *testing.T, client *kubernetes.Clientset, selector, node string) *corev1.Pod {
	t.Helper()
	t.Logf("waiting for ready pod: selector=%s node=%s", selector, node)
	var selected *corev1.Pod
	gomega.Eventually(func() (bool, error) {
		options := metav1.ListOptions{LabelSelector: selector}
		if node != "" {
			options.FieldSelector = "spec.nodeName=" + node
		}
		pods, err := client.CoreV1().Pods(hppNamespace).List(ctx, options)
		if err != nil {
			return false, err
		}
		for _, pod := range pods.Items {
			if pod.DeletionTimestamp != nil || pod.Spec.NodeName == "" {
				continue
			}
			for _, condition := range pod.Status.Conditions {
				if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
					selected = pod.DeepCopy()
					return true, nil
				}
			}
		}
		return false, nil
	}, 5*time.Minute, 2*time.Second).Should(gomega.BeTrue(), "need a ready pod for selector %s on node %s", selector, node)
	t.Logf("selected ready pod %s/%s on node %s", selected.Namespace, selected.Name, selected.Spec.NodeName)
	return selected
}

// Derive the CSI path from the deployed pod instead of assuming a pool-name convention.
func poolRemountCSIPath(t *testing.T, pod *corev1.Pod, poolPath string) string {
	t.Helper()
	for _, volume := range pod.Spec.Volumes {
		if volume.HostPath == nil || filepath.Clean(volume.HostPath.Path) != filepath.Clean(poolPath) {
			continue
		}
		for _, container := range pod.Spec.Containers {
			if container.Name != remountDriverContainer {
				continue
			}
			for _, mount := range container.VolumeMounts {
				if mount.Name == volume.Name {
					return filepath.Join(mount.MountPath, "csi")
				}
			}
		}
	}
	t.Fatalf("CSI pod %s does not expose host pool path %s", pod.Name, poolPath)
	return ""
}

// Recovery must happen in the running process, rather than through a replacement pod or container.
func expectPoolRemountPodUnchanged(ctx context.Context, t *testing.T, client *kubernetes.Clientset, original *corev1.Pod, container string) {
	t.Helper()
	current, err := client.CoreV1().Pods(original.Namespace).Get(ctx, original.Name, metav1.GetOptions{})
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	gomega.Expect(current.UID).To(gomega.Equal(original.UID), "mount recovery must not replace pod %s", original.Name)
	gomega.Expect(current.DeletionTimestamp).To(gomega.BeNil())
	for _, before := range original.Status.ContainerStatuses {
		if before.Name != container {
			continue
		}
		for _, after := range current.Status.ContainerStatuses {
			if after.Name == container {
				gomega.Expect(after.RestartCount).To(gomega.Equal(before.RestartCount), "container %s restarted instead of recovering its mounts", container)
				gomega.Expect(after.ContainerID).To(gomega.Equal(before.ContainerID))
				gomega.Expect(after.State.Running).ToNot(gomega.BeNil())
				t.Logf("pod %s container %s stayed Running without restarts (restartCount=%d)", original.Name, container, after.RestartCount)
				return
			}
		}
	}
	t.Fatalf("container %s status is missing in pod %s", container, original.Name)
}

// Create a small quota-enforced PVC and wait for its consumer. Pin the second
// consumer to the first node so a healthy pool elsewhere cannot hide a broken remount.
func createPoolRemountConsumer(ctx context.Context, t *testing.T, client *kubernetes.Clientset, poolName string, size resource.Quantity, node string) *corev1.Pod {
	t.Helper()
	source := createQuotaVolumeSource(t, ctx, client, poolName, size, false)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "pool-remount-", Namespace: corev1.NamespaceDefault},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "test-ctr", Image: "alpine:latest", Command: []string{"sh", "-c", "sleep 3600"},
				VolumeMounts: []corev1.VolumeMount{{Name: "volume", MountPath: "/mnt/storage"}},
			}},
			Volumes: []corev1.Volume{{Name: "volume", VolumeSource: source}},
		},
	}
	if node != "" {
		pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{{
					Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{node},
				}}}},
			},
		}}
	}
	pod, err := client.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	t.Cleanup(func() {
		t.Logf("deleting remount consumer %s/%s before its PVC", pod.Namespace, pod.Name)
		err := client.CoreV1().Pods(pod.Namespace).Delete(context.Background(), pod.Name, metav1.DeleteOptions{})
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		gomega.Eventually(func() bool {
			_, err := client.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
			return apierrors.IsNotFound(err)
		}, 2*time.Minute, 2*time.Second).Should(gomega.BeTrue())
	})
	return waitForQuotaPVCConsumer(t, ctx, client, pod)
}

// Locate only this mounter's backing CSI PVC bind, never a workload PVC or global mount.
// The caller verifies its filesystem identity before unmounting this path.
func poolBackingBindPath(ctx context.Context, t *testing.T, client *kubernetes.Clientset, mounter *corev1.Pod) string {
	t.Helper()
	for _, volume := range mounter.Spec.Volumes {
		if volume.Name != "data" || volume.PersistentVolumeClaim == nil {
			continue
		}
		claim, err := client.CoreV1().PersistentVolumeClaims(mounter.Namespace).Get(ctx,
			volume.PersistentVolumeClaim.ClaimName, metav1.GetOptions{})
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		gomega.Expect(claim.Status.Phase).To(gomega.Equal(corev1.ClaimBound))
		gomega.Expect(claim.Spec.VolumeName).ToNot(gomega.BeEmpty())
		path := filepath.Join("/var/lib/kubelet/pods", string(mounter.UID), "volumes",
			"kubernetes.io~csi", claim.Spec.VolumeName, "mount")
		t.Logf("backing PVC %s/%s uses kubelet bind %s", claim.Namespace, claim.Name, path)
		return path
	}
	t.Fatal("filesystem pool mounter has no backing PVC")
	return ""
}

// Select by the actual node filesystem, since Filesystem volume mode alone does not
// distinguish ext4 from XFS. Pin the first consumer to the node inspected here.
func filesystemPoolForRemount(ctx context.Context, t *testing.T, client *kubernetes.Clientset, fsType string) (hostpathprovisionerv1.StoragePool, string) {
	t.Helper()
	hppClient, err := getHPPClient()
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	hppAPI := hppClient.HostpathprovisionerV1beta1().HostPathProvisioners()
	hpp, err := hppAPI.Get(ctx, hppName, metav1.GetOptions{})
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	for _, pool := range hpp.Spec.StoragePools {
		if pool.PVCTemplate == nil || (pool.PVCTemplate.VolumeMode != nil &&
			*pool.PVCTemplate.VolumeMode != corev1.PersistentVolumeFilesystem) {
			continue
		}
		waitForMounters(hppAPI, ctx, pool.Name)
		mounter := readyPoolRemountPod(ctx, t, client,
			fmt.Sprintf("kubevirt.io.hostpath-provisioner/storagePool=%s-hpp", pool.Name), "")
		// Pod readiness can precede the mounter's first successful quota setup.
		var info poolRemountInfo
		gomega.Eventually(func() error {
			var err error
			info, err = readPoolRemountInfo(mounter.Name, "mounter", filepath.Join(pool.Path, "csi"), true)
			return err
		}, 2*time.Minute, time.Second).Should(gomega.Succeed(), "pool %s must be mounted on the node", pool.Name)
		t.Logf("pool %s on node %s has filesystem %s; looking for %s", pool.Name, mounter.Spec.NodeName, info.FSType, fsType)
		if info.FSType == fsType {
			return pool, mounter.Spec.NodeName
		}
	}
	t.Skipf("requires a Filesystem pool mounted as %s; apply deploy/tests/hostpathprovisioner_ceph_ext4_xfs_pools_cr.yaml and storageclass_wffc_ceph_pool_quota_xfs.yaml", fsType)
	return hostpathprovisionerv1.StoragePool{}, ""
}

// Run sequentially on a test cluster: remove either the final pool mount or its backing bind.
// Only the final target must be available; no kubelet-path recovery is required.
func runStoragePoolRemountKeepsQuota(t *testing.T, mode corev1.PersistentVolumeMode, removeBackingBind bool, fsType string) {
	t.Helper()
	gomega.RegisterTestingT(t)
	ctx := context.Background()
	client, err := getKubeClient()
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	var pool hostpathprovisionerv1.StoragePool
	var firstNode string
	if fsType != "" {
		pool, firstNode = filesystemPoolForRemount(ctx, t, client, fsType)
	} else {
		pool = getStoragePoolsForModes(t, ctx, mode)[0]
	}
	waitForCSIDS(t, client, ctx)
	volumeSize := resource.MustParse("64Mi")

	// 1. Establish working provisioning and quota enforcement before removing a mount.
	first := createPoolRemountConsumer(ctx, t, client, pool.Name, volumeSize, firstNode)
	verifyVolumeQuota(t, *first, volumeSize.Value())
	mounter := readyPoolRemountPod(ctx, t, client,
		fmt.Sprintf("kubevirt.io.hostpath-provisioner/storagePool=%s-hpp", pool.Name), first.Spec.NodeName)
	ds, err := client.AppsV1().DaemonSets(hppNamespace).Get(ctx, hppCSIName, metav1.GetOptions{})
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	selector, err := metav1.LabelSelectorAsSelector(ds.Spec.Selector)
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	csiPod := readyPoolRemountPod(ctx, t, client, selector.String(), first.Spec.NodeName)
	target := filepath.Join(pool.Path, "csi")
	csiTarget := poolRemountCSIPath(t, csiPod, pool.Path)
	before, err := readPoolRemountInfo(mounter.Name, "mounter", target, true)
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	gomega.Expect(before.FSType).To(gomega.BeElementOf("ext4", "xfs"))
	if fsType != "" {
		gomega.Expect(before.FSType).To(gomega.Equal(fsType), "each subtest must exercise its named filesystem")
	}
	gomega.Expect(before.Root).To(gomega.Equal("/"), "use the full-filesystem Ceph pool fixtures for this test")
	gomega.Expect(requirePoolRemountQuotaFlags(before)).To(gomega.Succeed())
	csiBefore, err := readPoolRemountInfo(csiPod.Name, remountDriverContainer, csiTarget, false)
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	gomega.Expect(poolRemountMatches(csiBefore, before)).To(gomega.Succeed())

	// 2. Save a file inside the first PVC and locate that same file through CSI's pool view.
	claim, err := client.CoreV1().PersistentVolumeClaims(first.Namespace).Get(ctx,
		first.Spec.Volumes[0].PersistentVolumeClaim.ClaimName, metav1.GetOptions{})
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	pv, err := client.CoreV1().PersistentVolumes().Get(ctx, claim.Spec.VolumeName, metav1.GetOptions{})
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	gomega.Expect(pv.Spec.CSI).ToNot(gomega.BeNil())
	marker := "before-unmount-" + string(first.UID)
	_, err = RunKubeCtlCommand("exec", "-n", first.Namespace, first.Name, "-c", "test-ctr", "--",
		"sh", "-ec", `printf '%s' "$1" > /mnt/storage/remount-marker`, "sh", marker)
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	csiMarker := filepath.Join(csiTarget, pv.Spec.CSI.VolumeHandle, "remount-marker")
	out, err := execPoolRemountCommand(csiPod.Name, remountDriverContainer, false, "/usr/bin/cat", csiMarker)
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	gomega.Expect(out).To(gomega.Equal(marker))

	// 3. Removing a backing bind must leave the final target usable. Removing the
	// final target itself exercises the existing mounter loop's normal remount.
	unmountPath := target
	if removeBackingBind {
		gomega.Expect(mode).To(gomega.Equal(corev1.PersistentVolumeFilesystem))
		unmountPath = poolBackingBindPath(ctx, t, client, mounter)
		backing, err := readPoolRemountInfo(mounter.Name, "mounter", unmountPath, true)
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		gomega.Expect(poolRemountMatches(backing, before)).To(gomega.Succeed())
	}
	t.Logf("unmounting %s on node %s; HPP target %s must stay usable (%s, device %s)",
		unmountPath, first.Spec.NodeName, target, before.FSType, before.Device)
	_, err = execPoolRemountCommand(mounter.Name, "mounter", true, "/usr/bin/umount", "--", unmountPath)
	gomega.Expect(err).ToNot(gomega.HaveOccurred(), "the test must actually unmount %s", unmountPath)
	checkPoolAccess := func() error {
		node, err := readPoolRemountInfo(mounter.Name, "mounter", target, true)
		if err != nil {
			return err
		}
		if err := poolRemountMatches(node, before); err != nil {
			return err
		}
		csi, err := readPoolRemountInfo(csiPod.Name, remountDriverContainer, csiTarget, false)
		if err != nil {
			return err
		}
		if err := poolRemountMatches(csi, csiBefore); err != nil {
			return err
		}
		contents, err := execPoolRemountCommand(csiPod.Name, remountDriverContainer, false, "/usr/bin/cat", csiMarker)
		if err != nil {
			return err
		}
		if contents != marker {
			return fmt.Errorf("CSI pool view does not expose the original PVC data")
		}
		contents, err = execPoolRemountCommand(mounter.Name, "mounter", true, "/usr/bin/cat",
			filepath.Join(target, pv.Spec.CSI.VolumeHandle, "remount-marker"))
		if err != nil {
			return err
		}
		if contents != marker {
			return fmt.Errorf("node pool target does not expose the original PVC data")
		}
		return nil
	}
	if removeBackingBind {
		// The remaining binds must keep working even if kubelet's removed path stays absent.
		gomega.Consistently(checkPoolAccess, 15*time.Second, 2*time.Second).Should(gomega.Succeed(),
			"the node pool target and CSI view must remain usable after removing the backing bind")
	} else {
		gomega.Eventually(checkPoolAccess, 2*time.Minute, time.Second).Should(gomega.Succeed(),
			"the mounter should restore the pool target and CSI visibility")
	}
	t.Logf("node pool target %s is mounted with its original filesystem, quota flags, and data", target)

	// 4. Existing volumes must retain their data and hard limits after the unmount.
	out, err = RunKubeCtlCommand("exec", "-n", first.Namespace, first.Name, "-c", "test-ctr", "--", "cat", "/mnt/storage/remount-marker")
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	gomega.Expect(out).To(gomega.Equal(marker))
	verifyVolumeQuota(t, *first, volumeSize.Value())

	// 5. A fresh PVC must also provision and enforce its quota on this exact node.
	t.Logf("provisioning another quota-enforced PVC on the same node %s", first.Spec.NodeName)
	second := createPoolRemountConsumer(ctx, t, client, pool.Name, volumeSize, first.Spec.NodeName)
	gomega.Expect(second.Spec.NodeName).To(gomega.Equal(first.Spec.NodeName))
	verifyVolumeQuota(t, *second, volumeSize.Value())
	gomega.Expect(checkPoolAccess()).To(gomega.Succeed(), "the final pool target must still be mounted on the node")
	expectPoolRemountPodUnchanged(ctx, t, client, mounter, "mounter")
	expectPoolRemountPodUnchanged(ctx, t, client, csiPod, remountDriverContainer)
	t.Logf("%s pool %s: target %s, data, existing quotas, and new PVC quotas verified after unmounting %s",
		mode, pool.Name, target, unmountPath)
}

// The normal block-pool loop must remount its filesystem and continue enforcing PVC quotas.
func TestBlockStoragePoolRemountKeepsQuota(t *testing.T) {
	runStoragePoolRemountKeepsQuota(t, corev1.PersistentVolumeBlock, false, "")
}

// Verify final-target remounting and quotas separately on actual ext4 and XFS pools.
func TestFilesystemStoragePoolRemountKeepsQuota(t *testing.T) {
	for _, fsType := range []string{"ext4", "xfs"} {
		t.Run(fsType, func(t *testing.T) {
			runStoragePoolRemountKeepsQuota(t, corev1.PersistentVolumeFilesystem, false, fsType)
		})
	}
}

// Removing kubelet's backing bind must preserve the final node target and PVC quotas.
// The removed bind is not restored by this test and need not be recreated by the mounter.
func TestFilesystemStoragePoolBackingBindUnmountKeepsQuota(t *testing.T) {
	for _, fsType := range []string{"ext4", "xfs"} {
		t.Run(fsType, func(t *testing.T) {
			runStoragePoolRemountKeepsQuota(t, corev1.PersistentVolumeFilesystem, true, fsType)
		})
	}
}
