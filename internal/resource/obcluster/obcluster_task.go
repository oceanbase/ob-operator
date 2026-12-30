/*
Copyright (c) 2023 OceanBase
ob-operator is licensed under Mulan PSL v2.
You can use this software according to the terms and conditions of the Mulan PSL v2.
You may obtain a copy of Mulan PSL v2 at:
         http://license.coscl.org.cn/MulanPSL2
THIS SOFTWARE IS PROVIDED ON AN "AS IS" BASIS, WITHOUT WARRANTIES OF ANY KIND,
EITHER EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO NON-INFRINGEMENT,
MERCHANTABILITY OR FIT FOR A PARTICULAR PURPOSE.
See the Mulan PSL v2 for more details.
*/
//go:generate task_register $GOFILE

package obcluster

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	kubeerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	apitypes "github.com/oceanbase/ob-operator/api/types"
	v1alpha1 "github.com/oceanbase/ob-operator/api/v1alpha1"
	"github.com/oceanbase/ob-operator/internal/clientcache"
	obcfg "github.com/oceanbase/ob-operator/internal/config/operator"
	cmdconst "github.com/oceanbase/ob-operator/internal/const/cmd"
	obagentconst "github.com/oceanbase/ob-operator/internal/const/obagent"
	oceanbaseconst "github.com/oceanbase/ob-operator/internal/const/oceanbase"
	clusterstatus "github.com/oceanbase/ob-operator/internal/const/status/obcluster"
	logserviceclusterstatus "github.com/oceanbase/ob-operator/internal/const/status/oblogservicecluster"
	serverstatus "github.com/oceanbase/ob-operator/internal/const/status/observer"
	zonestatus "github.com/oceanbase/ob-operator/internal/const/status/obzone"
	resourceutils "github.com/oceanbase/ob-operator/internal/resource/utils"
	"github.com/oceanbase/ob-operator/pkg/helper"
	"github.com/oceanbase/ob-operator/pkg/helper/converter"
	helpermodel "github.com/oceanbase/ob-operator/pkg/helper/model"
	"github.com/oceanbase/ob-operator/pkg/oceanbase-sdk/model"
	"github.com/oceanbase/ob-operator/pkg/oceanbase-sdk/operation"
	"github.com/oceanbase/ob-operator/pkg/oceanbase-sdk/param"
	obutil "github.com/oceanbase/ob-operator/pkg/oceanbase-sdk/util"
	"github.com/oceanbase/ob-operator/pkg/task/builder"
	tasktypes "github.com/oceanbase/ob-operator/pkg/task/types"
)

var taskMap = builder.NewTaskHub[*OBClusterManager]()

func WaitOBZoneTopologyMatch(_ *OBClusterManager) tasktypes.TaskError {
	// TODO
	return nil
}

func WaitOBZoneDeleted(m *OBClusterManager) tasktypes.TaskError {
	waitSuccess := false
	for i := 1; i < obcfg.GetConfig().Time.ServerDeleteTimeoutSeconds; i++ {
		obcluster, err := m.getOBCluster()
		if err != nil {
			return errors.Wrap(err, "get obcluster failed")
		}
		zoneDeleted := true
		for _, zoneStatus := range obcluster.Status.OBZoneStatus {
			found := false
			for _, zone := range m.OBCluster.Spec.Topology {
				if zoneStatus.Zone == m.generateZoneName(zone.Zone) {
					found = true
					break
				}
			}
			if !found {
				m.Logger.Info("OBZone not in spec, still not deleted", "zone", zoneStatus.Zone)
				zoneDeleted = false
				break
			}
		}
		if zoneDeleted {
			m.Logger.V(oceanbaseconst.LogLevelTrace).Info("All zone deleted")
			waitSuccess = true
			break
		}
		time.Sleep(time.Second * 1)
	}
	if waitSuccess {
		return nil
	}
	return errors.Errorf("OBCluster %s zone still not deleted when timeout", m.OBCluster.Name)
}

func ModifyOBZoneReplica(m *OBClusterManager) tasktypes.TaskError {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obzoneList, err := m.listOBZones()
		if err != nil {
			m.Logger.Error(err, "List obzone failed")
			return errors.Wrapf(err, "List obzone of obcluster %s failed", m.OBCluster.Name)
		}
		for _, zone := range m.OBCluster.Spec.Topology {
			for _, obzone := range obzoneList.Items {
				if zone.Zone == obzone.Spec.Topology.Zone && zone.Replica != obzone.Spec.Topology.Replica {
					m.Logger.Info("Modify obzone replica", "obzone", zone.Zone)
					obzone.Spec.Topology.Replica = zone.Replica
					err = m.Client.Update(m.Ctx, &obzone)
					if err != nil {
						return errors.Wrapf(err, "Modify obzone %s replica failed", zone.Zone)
					}
				}
			}
		}
		return nil
	})
}

func DeleteOBZone(m *OBClusterManager) tasktypes.TaskError {
	zonesToDelete, err := m.getZonesToDelete()
	if err != nil {
		return errors.Wrap(err, "Failed to get obzones to delete")
	}
	for _, zone := range zonesToDelete {
		err = m.Client.Delete(m.Ctx, &zone)
		if err != nil {
			return errors.Wrapf(err, "Delete obzone %s", zone.Name)
		}
		m.Recorder.Event(m.OBCluster, "DeleteOBZone", "", fmt.Sprintf("Delete obzone %s successfully", zone.Name))
	}
	return nil
}

func CreateOBZone(m *OBClusterManager) tasktypes.TaskError {
	m.Logger.V(oceanbaseconst.LogLevelTrace).Info("Create obzones")
	blockOwnerDeletion := true
	ownerReferenceList := make([]metav1.OwnerReference, 0)
	ownerReference := metav1.OwnerReference{
		APIVersion:         m.OBCluster.APIVersion,
		Kind:               m.OBCluster.Kind,
		Name:               m.OBCluster.Name,
		UID:                m.OBCluster.GetUID(),
		BlockOwnerDeletion: &blockOwnerDeletion,
	}
	ownerReferenceList = append(ownerReferenceList, ownerReference)
	independentVolumeAnnoVal, independentVolumeAnnoExist := resourceutils.GetAnnotationField(m.OBCluster, oceanbaseconst.AnnotationsIndependentPVCLifecycle)
	singlePVCAnnoVal, singlePVCAnnoExist := resourceutils.GetAnnotationField(m.OBCluster, oceanbaseconst.AnnotationsSinglePVC)
	modeAnnoVal, modeAnnoExist := resourceutils.GetAnnotationField(m.OBCluster, oceanbaseconst.AnnotationsMode)
	migrateAnnoVal, migrateAnnoExist := resourceutils.GetAnnotationField(m.OBCluster, oceanbaseconst.AnnotationsSourceClusterAddress)
	deploymentMode := m.OBCluster.Spec.DeploymentMode
	for _, zone := range m.OBCluster.Spec.Topology {
		if m.OBCluster.Status.Status == clusterstatus.New && zone.ExcludeSysTenant {
			continue
		}
		zoneName := m.generateZoneName(zone.Zone)
		zoneExists := false
		for _, zoneStatus := range m.OBCluster.Status.OBZoneStatus {
			if zoneName == zoneStatus.Zone {
				zoneExists = true
				break
			}
		}
		if zoneExists {
			m.Logger.Info("Zone already exists", "zone", zoneName)
			continue
		}
		labels := make(map[string]string)
		labels[oceanbaseconst.LabelRefUID] = string(m.OBCluster.GetUID())
		labels[oceanbaseconst.LabelRefOBCluster] = m.OBCluster.Name
		finalizerName := oceanbaseconst.FinalizerDeleteOBZone
		finalizers := []string{finalizerName}
		obzone := &v1alpha1.OBZone{
			ObjectMeta: metav1.ObjectMeta{
				Name:            zoneName,
				Namespace:       m.OBCluster.Namespace,
				OwnerReferences: ownerReferenceList,
				Labels:          labels,
				Finalizers:      finalizers,
			},
			Spec: v1alpha1.OBZoneSpec{
				ClusterName:      m.OBCluster.Spec.ClusterName,
				ClusterId:        m.OBCluster.Spec.ClusterId,
				OBServerTemplate: m.OBCluster.Spec.OBServerTemplate,
				MonitorTemplate:  m.OBCluster.Spec.MonitorTemplate,
				BackupVolume:     m.OBCluster.Spec.BackupVolume,
				Topology:         zone,
				ServiceAccount:   m.OBCluster.Spec.ServiceAccount,
			},
		}
		obzone.Annotations = make(map[string]string)
		if independentVolumeAnnoExist {
			obzone.Annotations[oceanbaseconst.AnnotationsIndependentPVCLifecycle] = independentVolumeAnnoVal
		}
		if singlePVCAnnoExist {
			obzone.Annotations[oceanbaseconst.AnnotationsSinglePVC] = singlePVCAnnoVal
		}
		if modeAnnoExist {
			obzone.Annotations[oceanbaseconst.AnnotationsMode] = modeAnnoVal
		}
		if migrateAnnoExist {
			obzone.Annotations[oceanbaseconst.AnnotationsSourceClusterAddress] = migrateAnnoVal
		}
		if deploymentMode == oceanbaseconst.DeploymentModeSharedStorage {
			obzone.Annotations[oceanbaseconst.AnnotationsDeploymentMode] = oceanbaseconst.DeploymentModeSharedStorage
		}
		m.Logger.Info("Create obzone", "zone", zoneName)
		err := m.Client.Create(m.Ctx, obzone)
		if err != nil {
			m.Logger.Error(err, "Failed to create obzone", "zone", zone.Zone)
			return errors.Wrap(err, "create obzone")
		}
		m.Recorder.Event(m.OBCluster, "CreateOBZone", "", fmt.Sprintf("Create obzone %s successfully", zoneName))
	}
	return nil
}

func WaitLogServiceReady(m *OBClusterManager) tasktypes.TaskError {
	if m.OBCluster.Spec.LogServiceRef == nil {
		return errors.New("logServiceRef is required for shared_storage mode")
	}
	key := types.NamespacedName{
		Namespace: m.OBCluster.Namespace,
		Name:      m.OBCluster.Spec.LogServiceRef.Name,
	}
	timeoutSeconds := obcfg.GetConfig().Time.DefaultStateWaitTimeout
	if timeoutSeconds <= 0 {
		timeoutSeconds = oceanbaseconst.DefaultStateWaitTimeout
	}
	intervalSeconds := obcfg.GetConfig().Time.CommonCheckInterval
	if intervalSeconds <= 0 {
		intervalSeconds = oceanbaseconst.CommonCheckInterval
	}
	err := waitForLogServiceReady(
		m.Ctx,
		m.Client,
		key,
		time.Duration(timeoutSeconds)*time.Second,
		time.Duration(intervalSeconds)*time.Second,
	)
	if err != nil {
		return err
	}
	m.Logger.Info("LogService cluster is ready", "name", key.Name)
	return nil
}

func waitForLogServiceReady(ctx context.Context, kubeClient client.Client, key types.NamespacedName, timeout, interval time.Duration) error {
	lastObservedStatus := "not found"
	err := wait.PollUntilContextTimeout(ctx, interval, timeout, true, func(ctx context.Context) (bool, error) {
		lsCluster := &v1alpha1.OBLogServiceCluster{}
		if err := kubeClient.Get(ctx, key, lsCluster); err != nil {
			if kubeerrors.IsNotFound(err) {
				lastObservedStatus = "not found"
				return false, nil
			}
			return false, errors.Wrap(err, "get OBLogServiceCluster")
		}
		lastObservedStatus = lsCluster.Status.Status
		if lastObservedStatus == "" {
			lastObservedStatus = "empty"
		}
		return lsCluster.Status.Status == logserviceclusterstatus.Running, nil
	})
	if err != nil {
		return errors.Wrapf(err, "wait for OBLogServiceCluster %s to become running; last observed status: %s", key.Name, lastObservedStatus)
	}
	return nil
}

// Bootstrap remains registered for previously persisted flows and shared storage.
func Bootstrap(m *OBClusterManager) tasktypes.TaskError {
	manager, bootstrapServers, err := m.prepareBootstrap()
	if err != nil {
		return err
	}

	if m.OBCluster.Spec.DeploymentMode == oceanbaseconst.DeploymentModeSharedStorage {
		logServiceAccessPoint, buildErr := m.buildLogServiceAccessPoint()
		if buildErr != nil {
			return errors.Wrap(buildErr, "build logservice access point")
		}
		sharedStorageInfo, buildErr := m.buildSharedStorageInfo()
		if buildErr != nil {
			return errors.Wrap(buildErr, "build shared storage info")
		}
		err = manager.BootstrapSharedStorage(m.Ctx, bootstrapServers, logServiceAccessPoint, sharedStorageInfo)
	} else {
		err = manager.Bootstrap(m.Ctx, bootstrapServers)
	}
	if err != nil {
		m.Logger.Error(err, "bootstrap failed")
	} else {
		m.Recorder.Event(m.OBCluster, "Bootstrap", "", "Bootstrap successfully")
	}
	return err
}

func DispatchClassicBootstrap(m *OBClusterManager) tasktypes.TaskError {
	err := m.dispatchClassicBootstrap(func() (bootstrapStatement, error) {
		manager, seeds, err := m.prepareBootstrap()
		if err != nil {
			return nil, err
		}
		return manager.PrepareClassicBootstrap(m.Ctx, seeds)
	}, m.waitForDispatchedBootstrapResult)
	if err == nil {
		m.Recorder.Event(m.OBCluster, "Bootstrap", "", "Bootstrap successfully")
	}
	return err
}

// Use Or for compatibility
func CreateUsers(m *OBClusterManager) tasktypes.TaskError {
	err := m.createUser(oceanbaseconst.RootUser, m.OBCluster.Spec.UserSecrets.Root, oceanbaseconst.AllPrivilege)
	if err != nil {
		return errors.Wrap(err, "Create root user")
	}
	err = m.createUser(oceanbaseconst.OperatorUser, m.OBCluster.Spec.UserSecrets.Operator, oceanbaseconst.AllPrivilege)
	if err != nil {
		return errors.Wrap(err, "Create operator user")
	}
	err = m.createUser(obagentconst.MonitorUser, m.OBCluster.Spec.UserSecrets.Monitor, oceanbaseconst.SelectPrivilege)
	if err != nil {
		return errors.Wrap(err, "Create monitor user")
	}
	err = m.createUser(oceanbaseconst.ProxyUser, m.OBCluster.Spec.UserSecrets.ProxyRO, oceanbaseconst.SelectPrivilege)
	if err != nil {
		return errors.Wrap(err, "Create proxyro user")
	}
	return nil
}

func MaintainOBParameter(m *OBClusterManager) tasktypes.TaskError {
	parameterMap := make(map[string]apitypes.Parameter)
	for _, parameter := range m.OBCluster.Status.Parameters {
		m.Logger.V(oceanbaseconst.LogLevelDebug).Info("Build parameter map", "parameter", parameter.Name)
		parameterMap[parameter.Name] = parameter
	}
	for _, parameter := range m.OBCluster.Spec.Parameters {
		parameterStatus, parameterExists := parameterMap[parameter.Name]
		if !parameterExists {
			m.Logger.V(oceanbaseconst.LogLevelDebug).Info("Parameter not exists, need create", "param", parameter.Name)
			err := m.CreateOBParameter(&parameter)
			if err != nil {
				// since parameter is not a big problem, just log the error
				m.Logger.Error(err, "Create obparameter failed", "param", parameter.Name)
			}
		} else if parameterStatus.Value != parameter.Value {
			m.Logger.V(oceanbaseconst.LogLevelDebug).Info("Parameter value not matched, need update", "param", parameter.Name)
			err := m.UpdateOBParameter(&parameter)
			if err != nil {
				// since parameter is not a big problem, just log the error
				m.Logger.Error(err, "Update obparameter failed", "param", parameter.Name)
			}
		}
		m.Logger.V(oceanbaseconst.LogLevelDebug).Info("Remove parameter from map", "parameter", parameter.Name)
		delete(parameterMap, parameter.Name)
	}

	// delete parameters that not in spec definition
	for _, parameter := range parameterMap {
		m.Logger.V(oceanbaseconst.LogLevelDebug).Info("Delete parameter", "parameter", parameter.Name)
		err := m.DeleteOBParameter(&parameter)
		if err != nil {
			m.Logger.Error(err, "Failed to delete parameter")
		}
	}
	return nil
}

func ValidateUpgradeInfo(m *OBClusterManager) tasktypes.TaskError {
	// Get current obcluster version
	oceanbaseOperationManager, err := m.getOceanbaseOperationManager()
	if err != nil {
		return errors.Wrapf(err, "Failed to get operation manager of obcluster %s", m.OBCluster.Name)
	}
	// version, err := oceanbaseOperationManager.GetVersion()
	version, err := oceanbaseOperationManager.GetVersion(m.Ctx)
	if err != nil {
		return errors.Wrapf(err, "Failed to get version of obcluster %s", m.OBCluster.Name)
	}

	_, _, err = resourceutils.RunJob(m.Ctx, m.Client, m.Logger, m.OBCluster.Namespace,
		fmt.Sprintf("%s-upgrade-validate", m.OBCluster.Name),
		m.OBCluster.Spec.OBServerTemplate.Image,
		m.OBCluster.Spec.OBServerTemplate.PodFields,
		fmt.Sprintf(oceanbaseconst.CmdUpgradeValidateTemplate, version.String()))
	if err != nil {
		return errors.Wrap(err, "Upgrade is unsupported")
	}
	return nil
}

func UpgradeCheck(m *OBClusterManager) tasktypes.TaskError {
	return resourceutils.ExecuteUpgradeScript(m.Ctx, m.Client, m.Logger, m.OBCluster, oceanbaseconst.UpgradeCheckerScriptPath, "")
}

func BackupEssentialParameters(m *OBClusterManager) tasktypes.TaskError {
	oceanbaseOperationManager, err := m.getOceanbaseOperationManager()
	if err != nil {
		return errors.Wrapf(err, "Failed to get operation manager of obcluster %s", m.OBCluster.Name)
	}
	essentialParameters := make([]model.Parameter, 0)
	for _, parameter := range oceanbaseconst.UpgradeEssentialParameters {
		parameterValues, err := oceanbaseOperationManager.GetParameter(m.Ctx, parameter, nil)
		if err != nil {
			return errors.Wrapf(err, "Failed to get parameter %s", parameter)
		}
		essentialParameters = append(essentialParameters, parameterValues...)
	}

	contextMap := make(map[string]string)
	jsonContent, err := json.Marshal(essentialParameters)
	if err != nil {
		return errors.Wrap(err, "Failed to marshal essential parameters")
	}
	contextMap[oceanbaseconst.EssentialParametersKey] = string(jsonContent)
	contextObjectName := fmt.Sprintf("%s-%d-%s", m.OBCluster.Spec.ClusterName, m.OBCluster.Spec.ClusterId, oceanbaseconst.EssentialParametersKey)
	contextSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      contextObjectName,
			Namespace: m.OBCluster.Namespace,
		},
		Type:       "Opaque",
		StringData: contextMap,
	}
	err = m.Client.Create(m.Ctx, contextSecret)
	if err != nil {
		return errors.Wrap(err, "Create context secret object")
	}
	return nil
}

func BeginUpgrade(m *OBClusterManager) tasktypes.TaskError {
	return resourceutils.ExecuteUpgradeScript(m.Ctx, m.Client, m.Logger, m.OBCluster, oceanbaseconst.UpgradePreScriptPath, "")
}

func RollingUpgradeByZone(m *OBClusterManager) tasktypes.TaskError {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		zones, err := m.listOBZones()
		if err != nil {
			return errors.Wrap(err, "Failed to get obzone list")
		}
		for _, zone := range zones.Items {
			// update image and tag
			zone.Spec.OBServerTemplate.Image = m.OBCluster.Spec.OBServerTemplate.Image
			err = m.Client.Update(m.Ctx, &zone)
			if err != nil {
				return errors.Wrap(err, "Failed to update obzone image")
			}
			err = m.WaitOBZoneUpgradeFinished(zone.Name)
			if err != nil {
				return errors.Wrapf(err, "Wait obzone %s upgrade finish failed", zone.Name)
			}
		}
		return nil
	})
}

func FinishUpgrade(m *OBClusterManager) tasktypes.TaskError {
	return resourceutils.ExecuteUpgradeScript(m.Ctx, m.Client, m.Logger, m.OBCluster, oceanbaseconst.UpgradePostScriptPath, "")
}

type sysTenantReplicaOperator interface {
	GetPoolByName(ctx context.Context, poolName string) (*model.Pool, error)
	AlterPool(ctx context.Context, poolParam *model.PoolParam) error
	GetTenantByName(ctx context.Context, tenantName string) (*model.OBTenant, error)
	SetTenant(ctx context.Context, tenantSQLParam model.TenantSQLParam) error
	WaitTenantLocalityChangeFinished(ctx context.Context, tenantName string, timeoutSeconds int) error
}

func ModifySysTenantReplica(m *OBClusterManager) tasktypes.TaskError {
	oceanbaseOperationManager, err := m.getOceanbaseOperationManager()
	if err != nil {
		return errors.Wrapf(err, "Failed to get operation manager of obcluster %s", m.OBCluster.Name)
	}
	return m.modifySysTenantReplica(oceanbaseOperationManager)
}

func (m *OBClusterManager) modifySysTenantReplica(op sysTenantReplicaOperator) error {
	sysTopology := sysTenantTopology(m.OBCluster.Spec.Topology)
	desiredZones := make([]string, 0, len(sysTopology))
	for _, obzone := range sysTopology {
		desiredZones = append(desiredZones, obzone.Zone)
	}
	sysPool, err := op.GetPoolByName(m.Ctx, oceanbaseconst.SysTenantPool)
	if err != nil {
		return errors.Wrap(err, "Failed to get sys pool info")
	}
	zoneList := make([]string, 0)
	for _, existingZone := range strings.Split(sysPool.ZoneList, ";") {
		if existingZone != "" {
			zoneList = append(zoneList, existingZone)
		}
	}
	addedZone := false
	for _, zone := range desiredZones {
		found := false
		for _, existingZone := range zoneList {
			if zone == existingZone {
				found = true
				break
			}
		}
		if !found {
			zoneList = append(zoneList, zone)
			addedZone = true
		}
	}
	if addedZone {
		m.Logger.Info("Modify sys pool's zone list", "zone list", zoneList)
		err = op.AlterPool(m.Ctx, &model.PoolParam{
			PoolName: oceanbaseconst.SysTenantPool,
			ZoneList: zoneList,
		})
		if err != nil {
			return errors.Wrapf(err, "Failed to modify sys pool's zone list to %v", zoneList)
		}
	}
	sysTenant, err := op.GetTenantByName(m.Ctx, oceanbaseconst.SysTenant)
	if err != nil {
		return errors.Wrap(err, "Failed to get sys tenant info")
	}
	locality := sysTenant.Locality
	replicas := obutil.ConvertFromLocalityStr(locality)
	for _, zone := range desiredZones {
		found := false
		for _, replica := range replicas {
			if zone == replica.Zone {
				found = true
				break
			}
		}
		if !found {
			replicas = append(replicas, model.Replica{
				Type: oceanbaseconst.FullType,
				Num:  1,
				Zone: zone,
			})
			locality = obutil.ConvertToLocalityStr(replicas)
			m.Logger.Info("Modify sys tenant's locality when add zone", "locality", locality)
			err = op.SetTenant(m.Ctx, model.TenantSQLParam{
				TenantName: oceanbaseconst.SysTenant,
				Locality:   locality,
			})
			if err != nil {
				return errors.Wrapf(err, "Failed to set sys locality to %s", locality)
			}
			err = op.WaitTenantLocalityChangeFinished(m.Ctx, oceanbaseconst.SysTenant, obcfg.GetConfig().Time.LocalityChangeTimeoutSeconds)
			if err != nil {
				return errors.Wrapf(err, "Locality change to %s not finished after timeout", locality)
			}
		}
	}
	for _, replica := range replicas {
		found := false
		for _, zone := range desiredZones {
			if zone == replica.Zone {
				found = true
				break
			}
		}
		if !found {
			newReplicas := obutil.OmitZoneFromReplicas(replicas, replica.Zone)
			locality = obutil.ConvertToLocalityStr(newReplicas)
			m.Logger.Info("Modify sys tenant's locality when deleting zone", "locality", locality)
			err = op.SetTenant(m.Ctx, model.TenantSQLParam{
				TenantName: oceanbaseconst.SysTenant,
				Locality:   locality,
			})
			if err != nil {
				return errors.Wrapf(err, "Failed to set sys locality to %s", locality)
			}
			err = op.WaitTenantLocalityChangeFinished(m.Ctx, oceanbaseconst.SysTenant, obcfg.GetConfig().Time.LocalityChangeTimeoutSeconds)
			if err != nil {
				return errors.Wrapf(err, "Locality change to %s not finished after timeout", locality)
			}
			replicas = newReplicas
		}
	}
	newZoneList := make([]string, 0, len(zoneList))
	for _, zone := range zoneList {
		found := false
		for _, desiredZone := range desiredZones {
			if zone == desiredZone {
				found = true
				break
			}
		}
		if found {
			newZoneList = append(newZoneList, zone)
		}
	}
	if len(newZoneList) != len(zoneList) {
		m.Logger.Info("Modify sys pool's zone list when delete zone", "zone list", newZoneList)
		return op.AlterPool(m.Ctx, &model.PoolParam{
			PoolName: oceanbaseconst.SysTenantPool,
			ZoneList: newZoneList,
		})
	}
	return nil
}

func RestoreEssentialParameters(m *OBClusterManager) tasktypes.TaskError {
	oceanbaseOperationManager, err := m.getOceanbaseOperationManager()
	if err != nil {
		return errors.Wrapf(err, "Failed to get operation manager of obcluster %s", m.OBCluster.Name)
	}
	essentialParameters := make([]model.Parameter, 0)

	contextObjectName := fmt.Sprintf("%s-%d-%s", m.OBCluster.Spec.ClusterName, m.OBCluster.Spec.ClusterId, oceanbaseconst.EssentialParametersKey)
	contextSecret := &corev1.Secret{}
	err = m.Client.Get(m.Ctx, types.NamespacedName{
		Namespace: m.OBCluster.Namespace,
		Name:      contextObjectName,
	}, contextSecret)
	if err != nil {
		m.Logger.Error(err, "Failed to get context secret")
		// parameter can be set manually, just return here and emit an event
		m.Recorder.Event(m.OBCluster, "Warning", "Restore essential parameters failed", err.Error())
		return nil
	}

	encodedParameters := string(contextSecret.Data[oceanbaseconst.EssentialParametersKey])
	m.Logger.Info("Get encoded parameters", "parameters", encodedParameters)
	err = json.Unmarshal([]byte(encodedParameters), &essentialParameters)
	if err != nil {
		return errors.New("Parse encoded parameters failed")
	}

	for _, parameter := range essentialParameters {
		err = oceanbaseOperationManager.SetParameter(m.Ctx, parameter.Name, parameter.Value, &param.Scope{
			Name:  "server",
			Value: fmt.Sprintf("%s:%d", parameter.SvrIp, parameter.SvrPort),
		})
		if err != nil {
			return errors.Wrapf(err, "Failed to set parameter %s to %s:%d", parameter.Name, parameter.SvrIp, parameter.SvrPort)
		}
	}
	_ = m.Client.Delete(m.Ctx, contextSecret)
	m.Recorder.Event(m.OBCluster, "Upgrade", "", "Restore essential parameters successfully")
	return nil
}

func CheckAndCreateUserSecrets(m *OBClusterManager) tasktypes.TaskError {
	secretList := []string{
		m.OBCluster.Spec.UserSecrets.Operator,
		m.OBCluster.Spec.UserSecrets.Monitor,
		m.OBCluster.Spec.UserSecrets.ProxyRO,
	}
	var masterMonitorSecret *corev1.Secret
	for _, secret := range secretList {
		fetchedSec := &corev1.Secret{}
		err := m.Client.Get(m.Ctx, types.NamespacedName{Namespace: m.OBCluster.Namespace, Name: secret}, fetchedSec)
		if err != nil {
			if !kubeerrors.IsNotFound(err) {
				return errors.Wrapf(err, "Get secret %s/%s", m.OBCluster.Namespace, secret)
			}
			fetchedSec = &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: secret, Namespace: m.OBCluster.Namespace},
				Data:       map[string][]byte{"password": []byte(rand.String(16))},
			}
			if err := m.Client.Create(m.Ctx, fetchedSec); err != nil {
				return errors.Wrap(err, "Create secret "+secret)
			}
		}
		if secret == m.OBCluster.Spec.UserSecrets.Monitor {
			// Create writes to the API server, while Get may still read a stale
			// informer cache. Keep the returned Secret for remote-cluster copies.
			masterMonitorSecret = fetchedSec
		}
	}
	// create secret for monitor in remote K8s cluster if necessary
	for _, zone := range m.OBCluster.Spec.Topology {
		if zone.K8sCluster != "" {
			resClient, err := clientcache.GetCtrlRuntimeClientFromK8sName(m.Ctx, zone.K8sCluster)
			if err != nil {
				return errors.Wrapf(err, "Failed to get get client from k8s cluster: %s", zone.K8sCluster)
			}
			monitorSecret := &corev1.Secret{}
			err = resClient.Get(m.Ctx, types.NamespacedName{Namespace: m.OBCluster.Namespace, Name: m.OBCluster.Spec.UserSecrets.Monitor}, monitorSecret)
			if err != nil {
				if kubeerrors.IsNotFound(err) {
					// get the secret in master cluster
					monitorSecret = &corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{
							Name:      m.OBCluster.Spec.UserSecrets.Monitor,
							Namespace: m.OBCluster.Namespace,
						},
						Data: masterMonitorSecret.Data,
					}
					m.Logger.Info("Create monitor secret", "namespace", monitorSecret.Namespace, "secret", monitorSecret.Name, "k8sCluster", zone.K8sCluster)
					err = resClient.Create(m.Ctx, monitorSecret)
					if err != nil {
						return errors.Wrapf(err, "Failed to create secret %s/%s with credential of k8s cluster %s", monitorSecret.Namespace, monitorSecret.Name, zone.K8sCluster)
					}
				} else {
					return errors.Wrapf(err, "Failed to get secret %s/%s with credential of k8s cluster %s", m.OBCluster.Namespace, m.OBCluster.Spec.UserSecrets.Monitor, zone.K8sCluster)
				}
			}
		}
	}
	return nil
}

func CreateOBClusterService(m *OBClusterManager) tasktypes.TaskError {
	modeAnnoVal, modeAnnoExist := resourceutils.GetAnnotationField(m.OBCluster, oceanbaseconst.AnnotationsMode)
	if modeAnnoExist && modeAnnoVal == oceanbaseconst.ModeStandalone {
		svc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      m.OBCluster.GetName() + "-standalone-svc",
				Namespace: m.OBCluster.GetNamespace(),
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: v1alpha1.GroupVersion.String(),
					Kind:       "OBCluster",
					Name:       m.OBCluster.GetName(),
					UID:        m.OBCluster.GetUID(),
				}},
				Labels:      map[string]string{},
				Annotations: map[string]string{},
			},
			Spec: corev1.ServiceSpec{
				Ports: []corev1.ServicePort{{
					Name:       "sql",
					Protocol:   corev1.ProtocolTCP,
					Port:       2881,
					TargetPort: intstr.IntOrString{IntVal: 2881},
				}},
				Selector: map[string]string{
					oceanbaseconst.LabelRefOBCluster: m.OBCluster.GetName(),
				},
				Type: corev1.ServiceTypeNodePort,
			},
		}
		err := m.Client.Create(m.Ctx, svc)
		if kubeerrors.IsAlreadyExists(err) {
			// A controller may restart after the API created the Service but
			// before its task result was persisted.
			existing := &corev1.Service{}
			reader := m.APIReader
			if reader == nil {
				reader = m.Client
			}
			if getErr := reader.Get(m.Ctx, client.ObjectKeyFromObject(svc), existing); getErr != nil {
				return getErr
			}
			if resourceutils.IsLiveChild(existing, m.OBCluster, "OBCluster") && existing.Spec.Type == corev1.ServiceTypeNodePort &&
				len(existing.Spec.Selector) == 1 && existing.Spec.Selector[oceanbaseconst.LabelRefOBCluster] == m.OBCluster.Name &&
				len(existing.Spec.Ports) == 1 && existing.Spec.Ports[0].Port == 2881 && existing.Spec.Ports[0].TargetPort == intstr.FromInt(2881) &&
				(existing.Spec.Ports[0].Protocol == corev1.ProtocolTCP || existing.Spec.Ports[0].Protocol == "") {
				return nil
			}
		}
		if err != nil {
			m.Recorder.Event(m.OBCluster, "Warning", "Create standalone service failed", err.Error())
			return errors.Wrap(err, "Create service")
		}
	}
	return nil
}

func CheckImageReady(m *OBClusterManager) tasktypes.TaskError {
	return m.checkImageReady()
}

func CheckClusterMode(m *OBClusterManager) tasktypes.TaskError {
	modeAnnoVal, modeAnnoExist := resourceutils.GetAnnotationField(m.OBCluster, oceanbaseconst.AnnotationsMode)
	if modeAnnoExist {
		versionOutput, code, err := resourceutils.RunJobWithScheduling(m.Ctx, m.Client, m.Logger, m.OBCluster.Namespace,
			m.OBCluster.Name+"-get-version",
			m.OBCluster.Spec.OBServerTemplate.Image,
			m.OBCluster.Spec.OBServerTemplate.PodFields,
			resourceutils.BootstrapJobScheduling(m.OBCluster),
			"/home/admin/oceanbase/bin/oceanbase-helper version",
		)
		if err != nil {
			// Legacy helpers exit 1 for the unknown version subcommand.
			if code != int32(cmdconst.ExitCodeErr) {
				return errors.Wrap(err, "get OceanBase version")
			}
			switch modeAnnoVal {
			case oceanbaseconst.ModeStandalone:
				_, code, err = resourceutils.RunJobWithScheduling(m.Ctx, m.Client, m.Logger, m.OBCluster.Namespace,
					m.OBCluster.Name+"-standalone-validate",
					m.OBCluster.Spec.OBServerTemplate.Image,
					m.OBCluster.Spec.OBServerTemplate.PodFields,
					resourceutils.BootstrapJobScheduling(m.OBCluster),
					"/home/admin/oceanbase/bin/oceanbase-helper standalone validate",
				)
			case oceanbaseconst.ModeService:
				_, code, err = resourceutils.RunJobWithScheduling(m.Ctx, m.Client, m.Logger, m.OBCluster.Namespace,
					m.OBCluster.Name+"-service-validate",
					m.OBCluster.Spec.OBServerTemplate.Image,
					m.OBCluster.Spec.OBServerTemplate.PodFields,
					resourceutils.BootstrapJobScheduling(m.OBCluster),
					"/home/admin/oceanbase/bin/oceanbase-helper service validate",
				)
			}
			if err != nil && code > 1 {
				return errors.Wrap(err, "Failed to run service mode validate job")
			}
			return nil
		}
		version, err := helper.ParseVersionOutput(versionOutput)
		if err != nil {
			return errors.Wrap(err, "read version for cluster mode check")
		}
		currentVersion, err := helper.ParseOceanBaseVersion(version)
		if err != nil {
			return errors.Wrap(err, "parse version for cluster mode check")
		}
		switch modeAnnoVal {
		case oceanbaseconst.ModeStandalone:
			standaloneVersion, _ := helper.ParseOceanBaseVersion(oceanbaseconst.StandaloneMinVersion)
			if currentVersion.Cmp(standaloneVersion) < 0 {
				return errors.Errorf("Current version is lower than %s, does not support standalone mode", oceanbaseconst.StandaloneMinVersion)
			}
		case oceanbaseconst.ModeService:
			if strings.HasPrefix(version, oceanbaseconst.ServiceExcludeVersion) {
				return errors.Errorf("Current version is %s. 4.2.2.x does not support service mode", version)
			}
			requiredVersion, _ := helper.ParseOceanBaseVersion(oceanbaseconst.ServiceMinVersion)
			if currentVersion.Cmp(requiredVersion) < 0 {
				return errors.Errorf("Current version is lower than %s, does not support service mode", oceanbaseconst.ServiceMinVersion)
			}
		}
		m.Logger.Info("Run service mode validate job successfully", "version", version, "mode", modeAnnoVal)
	}
	return nil
}

func checkMigrationVersion(source *model.OBVersion, targetOutput string) error {
	target := strings.TrimSpace(targetOutput)
	if source.String() != target {
		return errors.Errorf("version mismatch source cluster: %s, target cluster: %s", source, target)
	}
	return nil
}

func CheckMigration(m *OBClusterManager) tasktypes.TaskError {
	m.Logger.Info("Check before migration")
	manager, err := m.getOceanbaseOperationManager()
	if err != nil {
		return errors.Wrap(err, "get operation manager")
	}

	// check version strictly matches
	targetVersionStr, _, err := resourceutils.RunJob(m.Ctx, m.Client, m.Logger, m.OBCluster.Namespace,
		fmt.Sprintf("%s-version", m.OBCluster.Name),
		m.OBCluster.Spec.OBServerTemplate.Image,
		m.OBCluster.Spec.OBServerTemplate.PodFields,
		oceanbaseconst.CmdVersion)
	if err != nil {
		return errors.Wrap(err, "get target oceanbase version")
	}

	sourceVersion, err := manager.GetVersion(m.Ctx)
	if err != nil {
		return errors.Wrap(err, "get source oceanbase version")
	}

	if err := checkMigrationVersion(sourceVersion, targetVersionStr); err != nil {
		return err
	}

	// check obzone matches topology
	obzoneList, err := manager.ListZones(m.Ctx)
	if err != nil {
		return errors.Wrap(err, "list obzones")
	}
	zoneMap := make(map[string]struct{})
	for _, zone := range obzoneList {
		zoneMap[zone.Name] = struct{}{}
	}

	extraZones := make([]string, 0)
	for _, obzone := range m.OBCluster.Spec.Topology {
		_, found := zoneMap[obzone.Zone]
		if !found {
			extraZones = append(extraZones, obzone.Zone)
		} else {
			delete(zoneMap, obzone.Zone)
		}
	}
	if len(extraZones) > 0 {
		return errors.Errorf("obzone %s defined but not in source cluster", strings.Join(extraZones, ","))
	}

	undefinedZones := make([]string, 0)
	for zone := range zoneMap {
		undefinedZones = append(undefinedZones, zone)
	}
	if len(undefinedZones) > 0 {
		return errors.Errorf("obzone %s not defined in obcluster's topology", strings.Join(undefinedZones, ","))
	}

	// check obcluster name and id
	obclusterNameParamList, err := manager.GetParameter(m.Ctx, oceanbaseconst.ClusterNameParam, nil)
	if err != nil {
		return errors.Wrap(err, "get obcluster name failed")
	}
	obclusterName := obclusterNameParamList[0].Value
	obclusterIdParamList, err := manager.GetParameter(m.Ctx, oceanbaseconst.ClusterIdParam, nil)
	if err != nil {
		return errors.Wrap(err, "get obcluster id failed")
	}
	obclusterId := obclusterIdParamList[0].Value
	if obclusterName != m.OBCluster.Spec.ClusterName {
		return errors.Errorf("Cluster name mismatch, source cluster: %s, current: %s", obclusterName, m.OBCluster.Spec.ClusterName)
	}
	if obclusterId != fmt.Sprintf("%d", m.OBCluster.Spec.ClusterId) {
		return errors.Errorf("Cluster id mismatch, source cluster: %s, current: %d", obclusterId, m.OBCluster.Spec.ClusterId)
	}
	return nil
}

func ScaleOBZonesVertically(m *OBClusterManager) tasktypes.TaskError {
	return m.rollingUpdateZones(m.changeZonesWhenScaling, zonestatus.ScaleVertically, zonestatus.Running, obcfg.GetConfig().Time.DefaultStateWaitTimeout)()
}

func ExpandPVC(m *OBClusterManager) tasktypes.TaskError {
	return m.modifyOBZonesAndCheckStatus(m.changeZonesWhenExpandingPVC, zonestatus.ExpandPVC, obcfg.GetConfig().Time.DefaultStateWaitTimeout)()
}

func ModifyServerTemplate(m *OBClusterManager) tasktypes.TaskError {
	return m.rollingUpdateZones(m.changeZonesWhenModifyingServerTemplate, zonestatus.ModifyServerTemplate, zonestatus.Running, obcfg.GetConfig().Time.DefaultStateWaitTimeout)()
}

func WaitOBZoneBootstrapReady(m *OBClusterManager) tasktypes.TaskError {
	return m.waitForBootstrapZones(serverstatus.BootstrapReady)
}

func WaitOBZoneRunning(m *OBClusterManager) tasktypes.TaskError {
	if m.OBCluster.Status.Status == clusterstatus.Bootstrapped {
		return m.waitForBootstrapZones(serverstatus.Running)
	}
	return m.generateWaitOBZoneStatusFunc(zonestatus.Running, obcfg.GetConfig().Time.DefaultStateWaitTimeout)()
}

func RollingUpdateOBZones(m *OBClusterManager) tasktypes.TaskError {
	return m.rollingUpdateZones(m.changeZonesWhenUpdatingOBServers, zonestatus.RollingUpdateServers, zonestatus.Running, obcfg.GetConfig().Time.ServerDeleteTimeoutSeconds)()
}

func CheckEnvironment(m *OBClusterManager) tasktypes.TaskError {
	return m.checkStorageEnvironment()
}

func AnnotateOBCluster(m *OBClusterManager) tasktypes.TaskError {
	// Annotate obcluster with mode
	supportStaticIP := false
	mode := m.OBCluster.Annotations[oceanbaseconst.AnnotationsMode]
	withMode := mode == oceanbaseconst.ModeService || mode == oceanbaseconst.ModeStandalone

	if withMode {
		supportStaticIP = true
	} else {
		serverList := &v1alpha1.OBServerList{}
		err := m.Client.List(m.Ctx, serverList, client.MatchingLabels{oceanbaseconst.LabelRefOBCluster: m.OBCluster.Name}, client.InNamespace(m.OBCluster.Namespace))
		if err != nil {
			return errors.Wrap(err, "List servers of obcluster")
		}
		if len(serverList.Items) == 0 {
			return errors.New("No server found for obcluster")
		}
		for _, server := range serverList.Items {
			if server.Status.CNI != oceanbaseconst.CNIUnknown {
				supportStaticIP = true
				break
			}
		}
	}

	if supportStaticIP {
		copied := m.OBCluster.DeepCopy()
		if copied.Annotations == nil {
			copied.Annotations = make(map[string]string)
		}
		copied.Annotations[oceanbaseconst.AnnotationsSupportStaticIP] = "true"
		err := m.Client.Patch(m.Ctx, copied, client.MergeFrom(m.OBCluster))
		if err != nil {
			return errors.Wrap(err, "Patch obcluster")
		}
		zones, err := m.listOBZones()
		if err != nil {
			return errors.Wrap(err, "List obzones")
		}
		for _, zone := range zones.Items {
			copiedZone := zone.DeepCopy()
			if copiedZone.Annotations == nil {
				copiedZone.Annotations = make(map[string]string)
			}
			copiedZone.Annotations[oceanbaseconst.AnnotationsSupportStaticIP] = "true"
			err = m.Client.Patch(m.Ctx, copiedZone, client.MergeFrom(&zone))
			if err != nil {
				return errors.Wrap(err, "Patch obzone")
			}
		}
	}
	return nil
}

// Shared storage splits this quota with libpalf. Only OBParameter should
// reconcile it, since scenario defaults can run after the quota is applied.
func shouldApplyScenarioParameter(deploymentMode, name string) bool {
	return deploymentMode != oceanbaseconst.DeploymentModeSharedStorage || !strings.EqualFold(name, "max_syslog_file_count")
}

func OptimizeClusterByScenario(m *OBClusterManager) tasktypes.TaskError {
	// start a job to read optimize parameters, ignore errors, only proceed with valid outputs and ignore the errors
	m.Logger.Info("Start to optimize obcluster parameters")
	jobName := fmt.Sprintf("optimize-cluster-%s-%s", m.OBCluster.Name, rand.String(6))
	output, code, _ := resourceutils.RunJobWithScheduling(
		m.Ctx, m.Client, m.Logger, m.OBCluster.Namespace,
		jobName,
		m.OBCluster.Spec.OBServerTemplate.Image,
		m.OBCluster.Spec.OBServerTemplate.PodFields,
		resourceutils.BootstrapJobScheduling(m.OBCluster),
		fmt.Sprintf("bin/oceanbase-helper optimize cluster %s", m.OBCluster.Spec.Scenario))
	if code == int32(cmdconst.ExitCodeOK) || code == int32(cmdconst.ExitCodeIgnorableErr) {
		optimizeConfig := &helpermodel.OptimizationResponse{}
		err := json.Unmarshal([]byte(output), optimizeConfig)
		if err != nil {
			m.Logger.Error(err, "Failed to parse optimization config")
		}
		if len(optimizeConfig.Parameters) == 0 {
			return nil
		}
		return m.withInitializationClient(tOptimizeClusterByScenario, func(conn *operation.OceanbaseOperationManager, _ string) error {
			for _, parameter := range optimizeConfig.Parameters {
				if !shouldApplyScenarioParameter(m.OBCluster.Spec.DeploymentMode, parameter.Name) {
					continue
				}
				m.Logger.Info("Set parameter %s to %s", parameter.Name, converter.ConvertFloat(parameter.Value))
				if err := conn.SetParameter(m.Ctx, parameter.Name, converter.ConvertFloat(parameter.Value), nil); err != nil {
					m.Logger.Error(err, "Failed to set parameter")
				}
			}
			return nil
		})
	}
	return nil
}

func AdjustParameters(m *OBClusterManager) tasktypes.TaskError {
	conn, err := m.getOceanbaseOperationManager()
	if err != nil {
		return errors.Wrap(err, "Get operation manager")
	}
	gvservers, err := conn.ListGVServers(m.Ctx)
	if err != nil {
		return errors.Wrap(err, "List gv servers")
	}
	zones, err := m.listOBZones()
	if err != nil {
		return errors.Wrap(err, "List obzones")
	}
	if len(zones.Items) == 0 {
		return errors.New("No obzone found")
	}

	oldResource := zones.Items[0].Spec.OBServerTemplate.Resource

	var maxAssignedCpu int64
	var maxAssignedMem int64
	var memoryLimitPercent float64
	for _, gvserver := range gvservers {
		if gvserver.MemAssigned > maxAssignedMem {
			if gvserver.MemoryLimit > oldResource.Memory.Value() {
				memoryLimitPercent = 0.9
			} else {
				memoryLimitPercent = float64(gvserver.MemoryLimit) / oldResource.Memory.AsApproximateFloat64()
			}
			maxAssignedMem = gvserver.MemAssigned
		}
		if gvserver.CPUAssigned > maxAssignedCpu {
			maxAssignedCpu = gvserver.CPUAssigned
		}
	}
	newResource := m.OBCluster.Spec.OBServerTemplate.Resource
	specMem := newResource.Memory.AsApproximateFloat64()
	specMemoryLimit := int64(specMem * memoryLimitPercent)

	targetMemoryLimit := max(specMemoryLimit, maxAssignedMem)
	m.Logger.V(oceanbaseconst.LogLevelDebug).
		Info("Adjust memory limit",
			"maxAssignedMem", maxAssignedMem,
			"specMem", specMem,
			"targetMemoryLimit", targetMemoryLimit,
			"percent", memoryLimitPercent,
		)

	copiedCluster := m.OBCluster.DeepCopy()

	foundMemoryLimit := false
	if newResource.Memory.Cmp(oldResource.Memory) != 0 {
		for i, p := range copiedCluster.Spec.Parameters {
			if p.Name == "memory_limit" {
				copiedCluster.Spec.Parameters[i].Value = fmt.Sprintf("%dM", targetMemoryLimit>>20)
				foundMemoryLimit = true
				break
			}
		}
		if !foundMemoryLimit {
			copiedCluster.Spec.Parameters = append(copiedCluster.Spec.Parameters, apitypes.Parameter{
				Name:  "memory_limit",
				Value: fmt.Sprintf("%dM", targetMemoryLimit>>20),
			})
		}
	}

	if oldResource.Cpu.Cmp(newResource.Cpu) != 0 {
		targetCpuCount := "16"
		if newResource.Cpu.Value() > 16 {
			targetCpuCount = newResource.Cpu.String()
		}
		foundCpuCount := false
		for i, p := range copiedCluster.Spec.Parameters {
			if p.Name == "cpu_count" {
				copiedCluster.Spec.Parameters[i].Value = targetCpuCount
				foundCpuCount = true
				break
			}
		}
		if !foundCpuCount {
			copiedCluster.Spec.Parameters = append(copiedCluster.Spec.Parameters, apitypes.Parameter{
				Name:  "cpu_count",
				Value: targetCpuCount,
			})
		}
	}

	err = m.Client.Patch(m.Ctx, copiedCluster, client.MergeFrom(m.OBCluster))
	if err != nil {
		m.Logger.V(oceanbaseconst.LogLevelDebug).Info("Patch obcluster", "obcluster", m.OBCluster.Name)
		return errors.Wrap(err, "Patch obcluster")
	}
	return nil
}

func CheckAndCreateNs(m *OBClusterManager) tasktypes.TaskError {
	for _, zone := range m.OBCluster.Spec.Topology {
		if zone.K8sCluster != "" {
			// create namespace if not exists
			resClient, err := clientcache.GetCtrlRuntimeClientFromK8sName(m.Ctx, zone.K8sCluster)
			if err != nil {
				return errors.Wrapf(err, "Failed to get get client from k8s cluster: %s", zone.K8sCluster)
			}
			ns := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: m.OBCluster.Namespace,
				},
			}
			err = resClient.Get(m.Ctx, types.NamespacedName{Name: m.OBCluster.Namespace}, ns)
			if err != nil {
				if kubeerrors.IsNotFound(err) {
					m.Logger.Info("Create namespace", "namespace", m.OBCluster.Namespace, "k8sCluster", zone.K8sCluster)
					err = resClient.Create(m.Ctx, ns)
					if err != nil {
						return errors.Wrapf(err, "Failed to create namespace %s with credential of k8s cluster %s", m.OBCluster.Namespace, zone.K8sCluster)
					}
				} else {
					return errors.Wrapf(err, "Failed to get namespace %s with credential of k8s cluster %s", m.OBCluster.Namespace, zone.K8sCluster)
				}
			}
		}
	}
	return nil
}
