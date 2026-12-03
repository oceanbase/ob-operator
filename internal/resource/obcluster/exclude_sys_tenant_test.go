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

package obcluster

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apitypes "github.com/oceanbase/ob-operator/api/types"
	"github.com/oceanbase/ob-operator/api/v1alpha1"
	obconst "github.com/oceanbase/ob-operator/internal/const/oceanbase"
	clusterstatus "github.com/oceanbase/ob-operator/internal/const/status/obcluster"
	serverstatus "github.com/oceanbase/ob-operator/internal/const/status/observer"
	zonestatus "github.com/oceanbase/ob-operator/internal/const/status/obzone"
	"github.com/oceanbase/ob-operator/internal/telemetry"
	"github.com/oceanbase/ob-operator/pkg/oceanbase-sdk/model"
)

func TestCreateOBZoneRespectsExcludeSysTenantByClusterStatus(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	logger := logr.Discard()

	baseCluster := func(status string, existingZones ...string) *v1alpha1.OBCluster {
		cluster := &v1alpha1.OBCluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "db",
				Name:      "obcluster",
				UID:       "cluster-uid",
			},
			Spec: v1alpha1.OBClusterSpec{
				ClusterName: "obcluster",
				ClusterId:   1,
				Topology: []apitypes.OBZoneTopology{
					{Zone: "zone1", Replica: 1},
					{Zone: "zone2", Replica: 1, ExcludeSysTenant: true},
				},
			},
			Status: v1alpha1.OBClusterStatus{Status: status},
		}
		for _, zoneName := range existingZones {
			cluster.Status.OBZoneStatus = append(cluster.Status.OBZoneStatus, apitypes.OBZoneReplicaStatus{
				Zone:   zoneName,
				Status: zonestatus.Running,
			})
		}
		return cluster
	}

	t.Run("New cluster creates only sys zones for bootstrap", func(t *testing.T) {
		cluster := baseCluster(clusterstatus.New)
		kubeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		manager := &OBClusterManager{
			Ctx:       context.Background(),
			OBCluster: cluster,
			Client:    kubeClient,
			Logger:    &logger,
			Recorder:  telemetry.NewRecorder(context.Background(), record.NewFakeRecorder(10)),
		}
		defer manager.Recorder.Done()
		if err := CreateOBZone(manager); err != nil {
			t.Fatalf("CreateOBZone() error = %v", err)
		}
		zones := &v1alpha1.OBZoneList{}
		if err := kubeClient.List(context.Background(), zones); err != nil {
			t.Fatal(err)
		}
		if len(zones.Items) != 1 || zones.Items[0].Spec.Topology.Zone != "zone1" {
			t.Fatalf("created zones = %+v, want only zone1", zones.Items)
		}
	})

	t.Run("AddOBZone creates deferred excludeSysTenant zone", func(t *testing.T) {
		cluster := baseCluster(clusterstatus.AddOBZone, "obcluster-1-zone1")
		kubeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		manager := &OBClusterManager{
			Ctx:       context.Background(),
			OBCluster: cluster,
			Client:    kubeClient,
			Logger:    &logger,
			Recorder:  telemetry.NewRecorder(context.Background(), record.NewFakeRecorder(10)),
		}
		defer manager.Recorder.Done()
		if err := CreateOBZone(manager); err != nil {
			t.Fatalf("CreateOBZone() error = %v", err)
		}
		zones := &v1alpha1.OBZoneList{}
		if err := kubeClient.List(context.Background(), zones); err != nil {
			t.Fatal(err)
		}
		if len(zones.Items) != 1 || zones.Items[0].Spec.Topology.Zone != "zone2" || !zones.Items[0].Spec.Topology.ExcludeSysTenant {
			t.Fatalf("created zones = %+v, want zone2 with ExcludeSysTenant=true", zones.Items)
		}
	})

	t.Run("MigrateFromExisting creates all zones", func(t *testing.T) {
		cluster := baseCluster(clusterstatus.MigrateFromExisting)
		kubeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		manager := &OBClusterManager{
			Ctx:       context.Background(),
			OBCluster: cluster,
			Client:    kubeClient,
			Logger:    &logger,
			Recorder:  telemetry.NewRecorder(context.Background(), record.NewFakeRecorder(10)),
		}
		defer manager.Recorder.Done()
		if err := CreateOBZone(manager); err != nil {
			t.Fatalf("CreateOBZone() error = %v", err)
		}
		zones := &v1alpha1.OBZoneList{}
		if err := kubeClient.List(context.Background(), zones); err != nil {
			t.Fatal(err)
		}
		if len(zones.Items) != 2 {
			t.Fatalf("created %d zones, want 2", len(zones.Items))
		}
	})
}

func TestReadyBootstrapZonesSkipsExcludedZones(t *testing.T) {
	const ns = "db"
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	cluster := &v1alpha1.OBCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "cluster", UID: "cluster-uid"},
		Spec: v1alpha1.OBClusterSpec{
			Topology: []apitypes.OBZoneTopology{
				{Zone: "zone2", Replica: 1, ExcludeSysTenant: true},
				{Zone: "zone1", Replica: 1},
			},
		},
	}
	sysZone := &v1alpha1.OBZone{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       ns,
			Name:            "cluster-1-zone1",
			UID:             "zone1-uid",
			Labels:          map[string]string{obconst.LabelRefOBCluster: cluster.Name},
			OwnerReferences: []metav1.OwnerReference{{Kind: "OBCluster", Name: cluster.Name, UID: cluster.UID}},
		},
		Spec: v1alpha1.OBZoneSpec{
			Topology: apitypes.OBZoneTopology{Zone: "zone1", Replica: 1},
		},
		Status: v1alpha1.OBZoneStatus{
			Status:         zonestatus.BootstrapReady,
			OBServerStatus: []apitypes.OBServerReplicaStatus{{Status: serverstatus.BootstrapReady, Server: "192.0.2.1"}},
		},
	}
	sysServer := &v1alpha1.OBServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       ns,
			Name:            "observer-1",
			UID:             "observer1-uid",
			Labels:          map[string]string{obconst.LabelRefOBCluster: cluster.Name, obconst.LabelRefOBZone: sysZone.Name},
			OwnerReferences: []metav1.OwnerReference{{Kind: "OBZone", Name: sysZone.Name, UID: sysZone.UID}},
		},
		Status: v1alpha1.OBServerStatus{
			Status: serverstatus.BootstrapReady,
			PodIp:  "192.0.2.1",
		},
	}

	manager := OBClusterManager{
		OBCluster: cluster,
		APIReader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(sysZone, sysServer).Build(),
	}
	zones, err := manager.readyBootstrapZones(context.Background(), serverstatus.BootstrapReady)
	if err != nil {
		t.Fatalf("readyBootstrapZones() error = %v", err)
	}
	if len(zones) != 1 || zones[0].Spec.Topology.Zone != "zone1" {
		t.Fatalf("readyBootstrapZones() = %+v, want only zone1", zones)
	}
	seeds := bootstrapSeeds(zones, "192.0.2.1", false)
	if len(seeds) != 1 || seeds[0].Zone != "zone1" || seeds[0].Server.Ip != "192.0.2.1" {
		t.Fatalf("bootstrapSeeds() = %+v, want single seed for zone1", seeds)
	}
}

type fakeSysTenantOperator struct {
	poolZoneList  string
	locality      string
	alterPoolArgs [][]string
	setLocalities []string
}

func (f *fakeSysTenantOperator) GetPoolByName(_ context.Context, _ string) (*model.Pool, error) {
	return &model.Pool{Name: obconst.SysTenantPool, ZoneList: f.poolZoneList}, nil
}

func (f *fakeSysTenantOperator) AlterPool(_ context.Context, poolParam *model.PoolParam) error {
	f.alterPoolArgs = append(f.alterPoolArgs, slices.Clone(poolParam.ZoneList))
	return nil
}

func (f *fakeSysTenantOperator) GetTenantByName(_ context.Context, _ string) (*model.OBTenant, error) {
	return &model.OBTenant{TenantName: obconst.SysTenant, Locality: f.locality}, nil
}

func (f *fakeSysTenantOperator) SetTenant(_ context.Context, param model.TenantSQLParam) error {
	f.setLocalities = append(f.setLocalities, param.Locality)
	return nil
}

func (f *fakeSysTenantOperator) WaitTenantLocalityChangeFinished(_ context.Context, _ string, _ int) error {
	return nil
}

func TestModifySysTenantReplica(t *testing.T) {
	logger := logr.Discard()

	t.Run("adding or keeping excludeSysTenant zone does not touch sys pool or tenant", func(t *testing.T) {
		op := &fakeSysTenantOperator{
			poolZoneList: "zone1",
			locality:     "FULL{1}@zone1",
		}
		manager := &OBClusterManager{
			Ctx:    context.Background(),
			Logger: &logger,
			OBCluster: &v1alpha1.OBCluster{
				Spec: v1alpha1.OBClusterSpec{
					Topology: []apitypes.OBZoneTopology{
						{Zone: "zone1", Replica: 1},
						{Zone: "zone2", Replica: 1, ExcludeSysTenant: true},
					},
				},
			},
		}
		if err := manager.modifySysTenantReplica(op); err != nil {
			t.Fatalf("modifySysTenantReplica() error = %v", err)
		}
		if len(op.alterPoolArgs) != 0 || len(op.setLocalities) != 0 {
			t.Fatalf("unexpected sys tenant mutations: alterPool=%v setLocalities=%v", op.alterPoolArgs, op.setLocalities)
		}
	})

	t.Run("adding normal sys zone skips excluded zone and avoids redundant second AlterPool", func(t *testing.T) {
		op := &fakeSysTenantOperator{
			poolZoneList: "zone1",
			locality:     "FULL{1}@zone1",
		}
		manager := &OBClusterManager{
			Ctx:    context.Background(),
			Logger: &logger,
			OBCluster: &v1alpha1.OBCluster{
				Spec: v1alpha1.OBClusterSpec{
					Topology: []apitypes.OBZoneTopology{
						{Zone: "zone1", Replica: 1},
						{Zone: "zone2", Replica: 1, ExcludeSysTenant: true},
						{Zone: "zone3", Replica: 1},
					},
				},
			},
		}
		if err := manager.modifySysTenantReplica(op); err != nil {
			t.Fatalf("modifySysTenantReplica() error = %v", err)
		}
		wantPools := [][]string{{"zone1", "zone3"}}
		if !reflect.DeepEqual(op.alterPoolArgs, wantPools) {
			t.Fatalf("alterPoolArgs = %v, want %v", op.alterPoolArgs, wantPools)
		}
		wantLocalities := []string{"FULL{1}@zone1, Full{1}@zone3"}
		if !reflect.DeepEqual(op.setLocalities, wantLocalities) {
			t.Fatalf("setLocalities = %v, want %v", op.setLocalities, wantLocalities)
		}
	})

	t.Run("deleting normal sys zone removes only removed sys zone and avoids redundant first AlterPool", func(t *testing.T) {
		op := &fakeSysTenantOperator{
			poolZoneList: "zone1;zone3",
			locality:     "FULL{1}@zone1,FULL{1}@zone3",
		}
		manager := &OBClusterManager{
			Ctx:    context.Background(),
			Logger: &logger,
			OBCluster: &v1alpha1.OBCluster{
				Spec: v1alpha1.OBClusterSpec{
					Topology: []apitypes.OBZoneTopology{
						{Zone: "zone1", Replica: 1},
						{Zone: "zone2", Replica: 1, ExcludeSysTenant: true},
					},
				},
			},
		}
		if err := manager.modifySysTenantReplica(op); err != nil {
			t.Fatalf("modifySysTenantReplica() error = %v", err)
		}
		wantPools := [][]string{{"zone1"}}
		if !reflect.DeepEqual(op.alterPoolArgs, wantPools) {
			t.Fatalf("alterPoolArgs = %v, want %v", op.alterPoolArgs, wantPools)
		}
		wantLocalities := []string{"FULL{1}@zone1"}
		if !reflect.DeepEqual(op.setLocalities, wantLocalities) {
			t.Fatalf("setLocalities = %v, want %v", op.setLocalities, wantLocalities)
		}
	})
}

func TestWaitOBZoneStatusRequiresAllTopologyZones(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	logger := logr.Discard()

	cluster := &v1alpha1.OBCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: "db", Name: "obcluster"},
		Spec: v1alpha1.OBClusterSpec{
			Topology: []apitypes.OBZoneTopology{
				{Zone: "zone1", Replica: 1},
				{Zone: "zone2", Replica: 1, ExcludeSysTenant: true},
			},
		},
		Status: v1alpha1.OBClusterStatus{
			OBZoneStatus: []apitypes.OBZoneReplicaStatus{
				{Zone: "obcluster-1-zone1", Status: zonestatus.Running},
			},
		},
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	manager := &OBClusterManager{
		Ctx:       context.Background(),
		OBCluster: cluster,
		Client:    kubeClient,
		Logger:    &logger,
	}
	if err := manager.generateWaitOBZoneStatusFunc(zonestatus.Running, 2)(); err == nil {
		t.Fatal("generateWaitOBZoneStatusFunc() succeeded while newly added zone is missing from status")
	}

	cluster.Status.OBZoneStatus = append(cluster.Status.OBZoneStatus, apitypes.OBZoneReplicaStatus{
		Zone:   "obcluster-1-zone2",
		Status: zonestatus.Running,
	})
	if err := kubeClient.Update(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	if err := manager.generateWaitOBZoneStatusFunc(zonestatus.Running, 2)(); err != nil {
		t.Fatalf("generateWaitOBZoneStatusFunc() unexpected error once all zones are running: %v", err)
	}
}
