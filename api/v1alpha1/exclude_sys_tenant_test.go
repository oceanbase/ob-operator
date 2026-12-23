/*
Copyright (c) 2026 OceanBase
ob-operator is licensed under Mulan PSL v2.
You can use this software according to the terms and conditions of the Mulan PSL v2.
You may obtain a copy of Mulan PSL v2 at:
         http://license.coscl.org.cn/MulanPSL2
THIS SOFTWARE IS PROVIDED ON AN "AS IS" BASIS, WITHOUT WARRANTIES OF ANY KIND,
EITHER EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO NON-INFRINGEMENT,
MERCHANTABILITY OR FIT FOR A PARTICULAR PURPOSE.
See the Mulan PSL v2 for more details.
*/

package v1alpha1

import (
	"strings"
	"testing"

	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apitypes "github.com/oceanbase/ob-operator/api/types"
)

func minimalValidOBClusterForTopologyValidation(topology []apitypes.OBZoneTopology) *OBCluster {
	cluster := &OBCluster{}
	cluster.Name = "test-cluster"
	cluster.Namespace = "default"
	cluster.Spec.ClusterName = "obcluster"
	cluster.Spec.ClusterId = 1
	cluster.Spec.Topology = topology
	cluster.Spec.OBServerTemplate = &apitypes.OBServerTemplate{
		Image: "oceanbase/oceanbase-cloud-native:4.3.5.0-100000202024123117",
		Resource: &apitypes.ResourceSpec{
			Cpu:    resource.MustParse("2"),
			Memory: resource.MustParse("10Gi"),
		},
		Storage: &apitypes.OceanbaseStorageSpec{
			DataStorage: &apitypes.StorageSpec{
				StorageClass: "standard",
				Size:         resource.MustParse("50Gi"),
			},
			RedoLogStorage: &apitypes.StorageSpec{
				StorageClass: "standard",
				Size:         resource.MustParse("50Gi"),
			},
			LogStorage: &apitypes.StorageSpec{
				StorageClass: "standard",
				Size:         resource.MustParse("20Gi"),
			},
		},
	}
	return cluster
}

func TestExcludeSysTenantValidation(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := storagev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	prevClient := clt
	clt = fake.NewClientBuilder().WithScheme(scheme).WithObjects(&storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{Name: "standard"},
	}).Build()
	t.Cleanup(func() {
		clt = prevClient
	})

	t.Run("rejects create when all zones exclude sys tenant", func(t *testing.T) {
		cluster := minimalValidOBClusterForTopologyValidation([]apitypes.OBZoneTopology{
			{Zone: "zone1", Replica: 1, ExcludeSysTenant: true},
			{Zone: "zone2", Replica: 1, ExcludeSysTenant: true},
		})
		_, err := cluster.ValidateCreate()
		if err == nil || !strings.Contains(err.Error(), "at least one zone must host the sys tenant") {
			t.Fatalf("ValidateCreate() error = %v, want at least one sys zone error", err)
		}
	})

	t.Run("accepts create when at least one zone hosts sys tenant", func(t *testing.T) {
		cluster := minimalValidOBClusterForTopologyValidation([]apitypes.OBZoneTopology{
			{Zone: "zone1", Replica: 1},
			{Zone: "zone2", Replica: 1, ExcludeSysTenant: true},
		})
		if _, err := cluster.ValidateCreate(); err != nil {
			t.Fatalf("ValidateCreate() unexpected error = %v", err)
		}
	})

	t.Run("rejects toggling excludeSysTenant on existing zone", func(t *testing.T) {
		oldCluster := minimalValidOBClusterForTopologyValidation([]apitypes.OBZoneTopology{
			{Zone: "zone1", Replica: 1},
			{Zone: "zone2", Replica: 1, ExcludeSysTenant: true},
		})
		toggledOff := oldCluster.DeepCopy()
		toggledOff.Spec.Topology[1].ExcludeSysTenant = false
		if _, err := toggledOff.ValidateUpdate(oldCluster); err == nil || !strings.Contains(err.Error(), "excludeSysTenant cannot be changed") {
			t.Fatalf("ValidateUpdate(false) error = %v, want immutability error", err)
		}

		toggledOn := oldCluster.DeepCopy()
		toggledOn.Spec.Topology[0].ExcludeSysTenant = true
		if _, err := toggledOn.ValidateUpdate(oldCluster); err == nil || !strings.Contains(err.Error(), "excludeSysTenant cannot be changed") {
			t.Fatalf("ValidateUpdate(true) error = %v, want immutability error", err)
		}
	})

	t.Run("allows adding and removing an excluded zone", func(t *testing.T) {
		oldCluster := minimalValidOBClusterForTopologyValidation([]apitypes.OBZoneTopology{
			{Zone: "zone1", Replica: 1},
		})
		added := oldCluster.DeepCopy()
		added.Spec.Topology = append(added.Spec.Topology, apitypes.OBZoneTopology{
			Zone:             "zone2",
			Replica:          1,
			ExcludeSysTenant: true,
		})
		if _, err := added.ValidateUpdate(oldCluster); err != nil {
			t.Fatalf("ValidateUpdate(add excluded zone) unexpected error = %v", err)
		}

		removed := oldCluster.DeepCopy()
		if _, err := removed.ValidateUpdate(added); err != nil {
			t.Fatalf("ValidateUpdate(remove excluded zone) unexpected error = %v", err)
		}
	})

	t.Run("rejects removing the last sys zone", func(t *testing.T) {
		oldCluster := minimalValidOBClusterForTopologyValidation([]apitypes.OBZoneTopology{
			{Zone: "zone1", Replica: 1},
			{Zone: "zone2", Replica: 1, ExcludeSysTenant: true},
		})
		nextCluster := oldCluster.DeepCopy()
		nextCluster.Spec.Topology = []apitypes.OBZoneTopology{
			{Zone: "zone2", Replica: 1, ExcludeSysTenant: true},
		}
		if _, err := nextCluster.ValidateUpdate(oldCluster); err == nil || !strings.Contains(err.Error(), "at least one zone must host the sys tenant") {
			t.Fatalf("ValidateUpdate(remove last sys zone) error = %v, want sys zone requirement error", err)
		}
	})
}
