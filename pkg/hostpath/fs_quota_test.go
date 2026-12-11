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
	"os"
	"path/filepath"
	"testing"

	. "github.com/onsi/gomega"
)

func TestDeleteVolumeMissingPathIsIdempotent(t *testing.T) {
	RegisterTestingT(t)

	Expect(DeleteVolume(t.TempDir(), "missing-volume")).To(Succeed())
}

func TestDeleteVolumeRemovesContentsWithoutQuota(t *testing.T) {
	RegisterTestingT(t)
	base := t.TempDir()
	path := filepath.Join(base, "volume")
	Expect(os.MkdirAll(filepath.Join(path, "nested"), 0755)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(path, "nested", "data"), []byte("contents"), 0600)).To(Succeed())
	// Removing a volume must also work on filesystems without project quota support.
	Expect(DeleteVolume(base, "volume")).To(Succeed())
	_, err := os.Stat(path)
	Expect(os.IsNotExist(err)).To(BeTrue())
}

func TestDeleteVolumeRejectsNonDirectory(t *testing.T) {
	RegisterTestingT(t)
	base := t.TempDir()
	path := filepath.Join(base, "file")
	Expect(os.WriteFile(path, []byte("keep"), 0600)).To(Succeed())
	// Reject other file types instead of treating them as volume directories.
	Expect(DeleteVolume(base, "file")).ToNot(Succeed())
	out, err := os.ReadFile(path)
	Expect(err).ToNot(HaveOccurred())
	Expect(string(out)).To(Equal("keep"))
}

// An inaccessible workload subdirectory must not affect allocation at the pool level.
func TestGetNextProjectIDIgnoresWorkloadDirectories(t *testing.T) {
	pool := t.TempDir()
	volume := filepath.Join(pool, "volume")
	nested := filepath.Join(volume, "private")
	if err := os.MkdirAll(nested, 0755); err != nil {
		t.Fatal(err)
	}
	poolID, err := getProjectID(pool)
	if err != nil {
		t.Skipf("test filesystem cannot read project IDs: %v", err)
	}
	volumeID, err := getProjectID(volume)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(nested, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(nested, 0755) })
	if _, err := os.ReadDir(nested); err == nil {
		t.Skip("test needs permissions that prevent reading the workload directory")
	}
	got, err := getNextProjectID(pool)
	if err != nil {
		t.Fatalf("allocation must not inspect workload directories: %v", err)
	}
	want := uint32(maxProjectID)
	for want == poolID || want == volumeID {
		want--
	}
	if got != want {
		t.Fatalf("project ID=%d, want %d", got, want)
	}
}
