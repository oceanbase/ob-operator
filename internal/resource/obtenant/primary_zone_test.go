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

package obtenant

import (
	"reflect"
	"strings"
	"testing"

	"github.com/oceanbase/ob-operator/api/v1alpha1"
)

func TestGenerateSpecPrimaryZone(t *testing.T) {
	manager := &OBTenantManager{}
	tests := []struct {
		name  string
		pools []v1alpha1.ResourcePoolSpec
		want  string
	}{
		{
			name: "3F distinct priorities",
			pools: []v1alpha1.ResourcePoolSpec{
				{Zone: "zone1", Priority: 3, Type: &v1alpha1.LocalityType{Name: "Full", Replica: 1, IsActive: true}},
				{Zone: "zone2", Priority: 2, Type: &v1alpha1.LocalityType{Name: "Full", Replica: 1, IsActive: true}},
				{Zone: "zone3", Priority: 1, Type: &v1alpha1.LocalityType{Name: "Full", Replica: 1, IsActive: true}},
			},
			want: "zone1;zone2;zone3;",
		},
		{
			name: "2F equal priorities",
			pools: []v1alpha1.ResourcePoolSpec{
				{Zone: "zone1", Priority: 1, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{Zone: "zone2", Priority: 1, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
			},
			want: "zone1,zone2;",
		},
		{
			name: "1F single zone keeps explicit zone",
			pools: []v1alpha1.ResourcePoolSpec{
				{Zone: "zone1", Priority: 1, Type: &v1alpha1.LocalityType{Name: "Full", Replica: 1, IsActive: true}},
			},
			want: "zone1;",
		},
		{
			name: "1F plus 1R uses RANDOM",
			pools: []v1alpha1.ResourcePoolSpec{
				{Zone: "zone1", Priority: 2, Type: &v1alpha1.LocalityType{Name: "Full", Replica: 1, IsActive: true}},
				{Zone: "zone2", Priority: 1, Type: &v1alpha1.LocalityType{Name: "Readonly", Replica: 1, IsActive: true}},
			},
			want: "RANDOM",
		},
		{
			name: "1F plus 1C uses RANDOM",
			pools: []v1alpha1.ResourcePoolSpec{
				{Zone: "zone1", Priority: 1, Type: &v1alpha1.LocalityType{Name: "F", Replica: 1, IsActive: true}},
				{Zone: "zone2", Priority: 1, Type: &v1alpha1.LocalityType{Name: "COLUMNSTORE", Replica: 1, IsActive: true}},
			},
			want: "RANDOM",
		},
		{
			name: "1F plus 1R plus 1C uses RANDOM",
			pools: []v1alpha1.ResourcePoolSpec{
				{Zone: "zone1", Priority: 3, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{Zone: "zone2", Priority: 2, Type: &v1alpha1.LocalityType{Name: "R", Replica: 1, IsActive: true}},
				{Zone: "zone3", Priority: 1, Type: &v1alpha1.LocalityType{Name: "C", Replica: 1, IsActive: true}},
			},
			want: "RANDOM",
		},
		{
			name: "3F plus 1R excludes readonly zone",
			pools: []v1alpha1.ResourcePoolSpec{
				{Zone: "zone1", Priority: 3, Type: &v1alpha1.LocalityType{Name: "Full", Replica: 1, IsActive: true}},
				{Zone: "zone2", Priority: 2, Type: &v1alpha1.LocalityType{Name: "Full", Replica: 1, IsActive: true}},
				{Zone: "zone3", Priority: 1, Type: &v1alpha1.LocalityType{Name: "Full", Replica: 1, IsActive: true}},
				{Zone: "zone4", Priority: 10, Type: &v1alpha1.LocalityType{Name: "READONLY", Replica: 1, IsActive: true}},
			},
			want: "zone1;zone2;zone3;",
		},
		{
			name: "2F plus 1L excludes logonly zone",
			pools: []v1alpha1.ResourcePoolSpec{
				{Zone: "zone1", Priority: 1, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{Zone: "zone2", Priority: 1, Type: &v1alpha1.LocalityType{Name: "F", Replica: 1, IsActive: true}},
				{Zone: "zone3", Priority: 2, Type: &v1alpha1.LocalityType{Name: "LOGONLY", Replica: 1, IsActive: true}},
			},
			want: "zone1,zone2;",
		},
		{
			name: "1F active with inactive readonly and nil type stays single zone",
			pools: []v1alpha1.ResourcePoolSpec{
				{Zone: "zone1", Priority: 1, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{Zone: "zone2", Priority: 1, Type: &v1alpha1.LocalityType{Name: "READONLY", Replica: 1, IsActive: false}},
				{Zone: "zone3", Priority: 1, Type: nil},
			},
			want: "zone1;",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := manager.generateSpecPrimaryZone(tc.pools)
			if got != tc.want {
				t.Fatalf("generateSpecPrimaryZone() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGenerateStatusPriorityMap(t *testing.T) {
	manager := &OBTenantManager{}
	tests := []struct {
		name        string
		primaryZone string
		want        map[string]int
	}{
		{
			name:        "empty primary zone",
			primaryZone: "",
			want:        map[string]int{},
		},
		{
			name:        "RANDOM primary zone",
			primaryZone: "RANDOM",
			want:        map[string]int{},
		},
		{
			name:        "lowercase random with spaces",
			primaryZone: " random ",
			want:        map[string]int{},
		},
		{
			name:        "ordered and grouped zones",
			primaryZone: "zone1;zone2,zone3",
			want: map[string]int{
				"zone1": 2,
				"zone2": 1,
				"zone3": 1,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := manager.generateStatusPriorityMap(tc.primaryZone)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("generateStatusPriorityMap(%q) = %v, want %v", tc.primaryZone, got, tc.want)
			}
		})
	}
}

func TestHasModifiedPrimaryZone(t *testing.T) {
	tests := []struct {
		name       string
		specPools  []v1alpha1.ResourcePoolSpec
		statusPZ   string
		statusPool []v1alpha1.ResourcePoolStatus
		want       bool
	}{
		{
			name: "1F plus 1R converged on RANDOM",
			specPools: []v1alpha1.ResourcePoolSpec{
				{Zone: "zone1", Priority: 1, Type: &v1alpha1.LocalityType{Name: "Full", Replica: 1, IsActive: true}},
				{Zone: "zone2", Priority: 1, Type: &v1alpha1.LocalityType{Name: "Readonly", Replica: 1, IsActive: true}},
			},
			statusPZ: "RANDOM",
			statusPool: []v1alpha1.ResourcePoolStatus{
				{ZoneList: "zone1", Priority: 0, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{ZoneList: "zone2", Priority: 0, Type: &v1alpha1.LocalityType{Name: "READONLY", Replica: 1, IsActive: true}},
			},
			want: false,
		},
		{
			name: "1F plus 1R detects non-RANDOM status",
			specPools: []v1alpha1.ResourcePoolSpec{
				{Zone: "zone1", Priority: 1, Type: &v1alpha1.LocalityType{Name: "Full", Replica: 1, IsActive: true}},
				{Zone: "zone2", Priority: 1, Type: &v1alpha1.LocalityType{Name: "Readonly", Replica: 1, IsActive: true}},
			},
			statusPZ: "zone1",
			statusPool: []v1alpha1.ResourcePoolStatus{
				{ZoneList: "zone1", Priority: 1, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{ZoneList: "zone2", Priority: 0, Type: &v1alpha1.LocalityType{Name: "READONLY", Replica: 1, IsActive: true}},
			},
			want: true,
		},
		{
			name: "2F detects RANDOM status drift",
			specPools: []v1alpha1.ResourcePoolSpec{
				{Zone: "zone1", Priority: 2, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{Zone: "zone2", Priority: 1, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
			},
			statusPZ: "RANDOM",
			statusPool: []v1alpha1.ResourcePoolStatus{
				{ZoneList: "zone1", Priority: 0, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{ZoneList: "zone2", Priority: 0, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
			},
			want: true,
		},
		{
			name: "1F detects RANDOM status drift",
			specPools: []v1alpha1.ResourcePoolSpec{
				{Zone: "zone1", Priority: 1, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
			},
			statusPZ: "RANDOM",
			statusPool: []v1alpha1.ResourcePoolStatus{
				{ZoneList: "zone1", Priority: 0, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
			},
			want: true,
		},
		{
			name: "3F plus 1R converged ignoring readonly priority",
			specPools: []v1alpha1.ResourcePoolSpec{
				{Zone: "zone1", Priority: 3, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{Zone: "zone2", Priority: 2, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{Zone: "zone3", Priority: 1, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{Zone: "zone4", Priority: 9, Type: &v1alpha1.LocalityType{Name: "READONLY", Replica: 1, IsActive: true}},
			},
			statusPZ: "zone1;zone2;zone3",
			statusPool: []v1alpha1.ResourcePoolStatus{
				{ZoneList: "zone1", Priority: 3, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{ZoneList: "zone2", Priority: 2, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{ZoneList: "zone3", Priority: 1, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{ZoneList: "zone4", Priority: 0, Type: &v1alpha1.LocalityType{Name: "READONLY", Replica: 1, IsActive: true}},
			},
			want: false,
		},
		{
			name: "3F plus 1R detects FULL zone priority change",
			specPools: []v1alpha1.ResourcePoolSpec{
				{Zone: "zone1", Priority: 1, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{Zone: "zone2", Priority: 2, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{Zone: "zone3", Priority: 3, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{Zone: "zone4", Priority: 1, Type: &v1alpha1.LocalityType{Name: "READONLY", Replica: 1, IsActive: true}},
			},
			statusPZ: "zone1;zone2;zone3",
			statusPool: []v1alpha1.ResourcePoolStatus{
				{ZoneList: "zone1", Priority: 3, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{ZoneList: "zone2", Priority: 2, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{ZoneList: "zone3", Priority: 1, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
				{ZoneList: "zone4", Priority: 0, Type: &v1alpha1.LocalityType{Name: "READONLY", Replica: 1, IsActive: true}},
			},
			want: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			manager := &OBTenantManager{
				OBTenant: &v1alpha1.OBTenant{
					Spec: v1alpha1.OBTenantSpec{Pools: tc.specPools},
					Status: v1alpha1.OBTenantStatus{
						Pools:            tc.statusPool,
						TenantRecordInfo: v1alpha1.TenantRecordInfo{PrimaryZone: tc.statusPZ},
					},
				},
			}
			if got := manager.hasModifiedPrimaryZone(); got != tc.want {
				t.Fatalf("hasModifiedPrimaryZone() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestGenerateRestoreOptionPrimaryZone(t *testing.T) {
	manager := &OBTenantManager{
		OBTenant: &v1alpha1.OBTenant{
			Spec: v1alpha1.OBTenantSpec{
				TenantName: "app",
				Pools: []v1alpha1.ResourcePoolSpec{
					{Zone: "zone1", Priority: 1, Type: &v1alpha1.LocalityType{Name: "FULL", Replica: 1, IsActive: true}},
					{Zone: "zone2", Priority: 1, Type: &v1alpha1.LocalityType{Name: "READONLY", Replica: 1, IsActive: true}},
				},
			},
		},
	}
	option := manager.generateRestoreOption()
	if !strings.Contains(option, "primary_zone=RANDOM&") {
		t.Fatalf("generateRestoreOption() = %q, want primary_zone=RANDOM", option)
	}
}
