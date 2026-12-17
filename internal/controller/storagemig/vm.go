/*
Copyright 2025 The KubeVirt Authors.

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
package storagemig

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/openshift/library-go/pkg/build/naming"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	virtv1 "kubevirt.io/api/core/v1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	migrations "kubevirt.io/kubevirt-migration-controller/api/migrationcontroller/v1alpha1"
	"kubevirt.io/kubevirt-migration-controller/internal/controller/storagemigplan"
	componenthelpers "kubevirt.io/kubevirt-migration-controller/pkg/component-helpers"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// forkliftPlanLabels are bare labels that forklift's Plan controller uses
// to locate and delete DVs/PVCs during plan cleanup. If these propagate
// to target DVs, forklift will delete them when the Plan is garbage-collected.
var forkliftPlanLabels = []string{
	"plan-name",
	"plan-namespace",
}

func (t *Task) canVMStorageMigrate(ctx context.Context, vmName string) (bool, error) {
	reason, _, err := componenthelpers.ValidateStorageMigrationPossibleForVM(ctx, t.Client, vmName, t.Owner.Namespace)
	if err != nil {
		return false, err
	}
	if reason != "" {
		return false, nil
	}
	return true, nil
}

// recordOfflineSourcePVCs stores source PVC identity in migration status before the VM volumes are swapped.
func (t *Task) recordOfflineSourcePVCs(planVM migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine) {
	for _, info := range t.Owner.Status.OfflineMigrations {
		if info.VMName == planVM.Name {
			return
		}
	}
	info := migrations.OfflineMigrationInfo{VMName: planVM.Name}
	for _, src := range planVM.SourcePVCs {
		info.SourcePVCs = append(info.SourcePVCs, migrations.OfflineMigrationSourcePVC{
			Name:      src.Name,
			Namespace: src.Namespace,
		})
	}
	t.Owner.Status.OfflineMigrations = append(t.Owner.Status.OfflineMigrations, info)
}

func (t *Task) offlineMigrateVM(ctx context.Context, planVM migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine) error {
	vm := &virtv1.VirtualMachine{}
	if err := t.Client.Get(ctx, types.NamespacedName{Namespace: t.Owner.Namespace, Name: planVM.Name}, vm); err != nil {
		return err
	}
	if _, message, err := componenthelpers.ValidatePVCsMatchForVM(ctx, t.Client, &planVM, t.Owner.Namespace); err != nil {
		return err
	} else if message != "" {
		return errors.New(message)
	}

	// Record source PVCs before updating the VM spec so deleteSource can reliably find them
	// even after the VM volumes are swapped to point at the target PVCs.
	t.recordOfflineSourcePVCs(planVM)

	t.Log.V(3).Info("Updating VM for offline storage migration", "vm", vm.Name)

	dvtSourceNames := make(map[string]struct{})
	for _, dvt := range vm.Spec.DataVolumeTemplates {
		dvtSourceNames[dvt.Name] = struct{}{}
	}

	dvTemplateCloneSources := make(map[string]string)
	for i, pvc := range planVM.TargetMigrationPVCs {
		if _, hasDVT := dvtSourceNames[planVM.SourcePVCs[i].Name]; hasDVT {
			dvTemplateCloneSources[*pvc.DestinationPVC.Name] = planVM.SourcePVCs[i].Name
		}
	}

	if err := t.updateVMForOfflineStorageMigration(ctx, vm, planVM, dvTemplateCloneSources); err != nil {
		return err
	}

	for i, pvc := range planVM.TargetMigrationPVCs {
		if _, hasDVT := dvtSourceNames[planVM.SourcePVCs[i].Name]; hasDVT {
			continue
		}
		apiPVC := &corev1.PersistentVolumeClaim{}
		if err := t.Client.Get(ctx, types.NamespacedName{Namespace: planVM.SourcePVCs[i].Namespace, Name: planVM.SourcePVCs[i].Name}, apiPVC); err != nil {
			return err
		}
		size, err := t.determineSourcePVCSize(ctx, apiPVC)
		if err != nil {
			return err
		}
		pvcObjectMeta := apiPVC.ObjectMeta
		dv := t.createTargetDV(pvc, size, pvcObjectMeta.Labels, pvcObjectMeta.Annotations, ptr.To(planVM.SourcePVCs[i].Name))
		if err := t.Client.Create(ctx, dv); err != nil {
			if !k8serrors.IsAlreadyExists(err) {
				return err
			}
		}
	}
	return nil
}

func (t *Task) liveMigrateVM(ctx context.Context, planVM migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine) error {
	// Get the virtual machine
	vm := &virtv1.VirtualMachine{}
	if err := t.Client.Get(ctx, types.NamespacedName{Namespace: t.Owner.Namespace, Name: planVM.Name}, vm); err != nil {
		return err
	}
	// Ensure the PVCs we are migrating are available in the VM.
	if _, message, err := componenthelpers.ValidatePVCsMatchForVM(ctx, t.Client, &planVM, t.Owner.Namespace); err != nil {
		return err
	} else if message != "" {
		return errors.New(message)
	}

	// Create the target DVs for the PVCs.
	for i, pvc := range planVM.TargetMigrationPVCs {
		// Determine the size of the source PVC.
		// Requires a get call since objectmeta is pruned on the embedded corev1.PersistentVolumeClaim in the planVM
		apiPVC := &corev1.PersistentVolumeClaim{}
		if err := t.Client.Get(ctx, types.NamespacedName{Namespace: planVM.SourcePVCs[i].Namespace, Name: planVM.SourcePVCs[i].Name}, apiPVC); err != nil {
			return err
		}
		if size, err := t.determineSourcePVCSize(ctx, apiPVC); err != nil {
			return err
		} else {
			pvcObjectMeta := apiPVC.ObjectMeta
			dv := t.createTargetDV(pvc, size, pvcObjectMeta.Labels, pvcObjectMeta.Annotations, nil)
			if err := t.Client.Create(ctx, dv); err != nil {
				if !k8serrors.IsAlreadyExists(err) {
					return err
				}
			}
		}
	}

	t.Log.V(3).Info("Updating VM for storage migration", "vm", vm.Name)
	// Update the VM to use the new PVCs.
	if err := t.updateVMForStorageMigration(ctx, vm, planVM); err != nil {
		return err
	}
	return nil
}

func (t *Task) determineSourcePVCSize(ctx context.Context, sourcePVC *corev1.PersistentVolumeClaim) (resource.Quantity, error) {
	if componenthelpers.HasDVOwnerRef(sourcePVC) {
		return t.determineDataVolumeSize(ctx, sourcePVC)
	}
	return sourcePVC.Spec.Resources.Requests[corev1.ResourceStorage], nil
}

func (t *Task) determineDataVolumeSize(ctx context.Context, sourcePVC *corev1.PersistentVolumeClaim) (resource.Quantity, error) {
	// TODO: Figure out how to handle the situation where someone has resized the PVC
	// but not the DataVolume (its immutable). We should use the same mechanism as CDI to determine the size (size check pod/annotation).
	dataVolume := &cdiv1.DataVolume{}
	if err := t.Client.Get(ctx, types.NamespacedName{Namespace: t.Owner.Namespace, Name: sourcePVC.Name}, dataVolume); err != nil {
		return resource.Quantity{}, err
	}
	if dataVolume.Spec.PVC != nil {
		return dataVolume.Spec.PVC.Resources.Requests[corev1.ResourceStorage], nil
	} else if dataVolume.Spec.Storage != nil {
		size := dataVolume.Spec.Storage.Resources.Requests[corev1.ResourceStorage]
		if sourcePVC.Spec.VolumeMode != nil && *sourcePVC.Spec.VolumeMode == corev1.PersistentVolumeBlock {
			// Aligning this with MTC behavior for feature parity
			// But ultimately this will be investigated for libvirt issues
			// https://github.com/migtools/mig-controller/blob/a3ff4c526d36af61e20bcf542ea95d97cb9bedcf/pkg/controller/directvolumemigration/pvcs.go#L110
			size = sourcePVC.Status.Capacity[corev1.ResourceStorage]
		}
		return size, nil
	}
	// Cannot figure out the size from the DataVolume, get the size from the PVC.
	return sourcePVC.Spec.Resources.Requests[corev1.ResourceStorage], nil
}

// createTargetDV builds a DataVolume for the target PVC. If sourcePVCName is nil or empty, the DV source is blank;
// otherwise it clones from the named PVC in the owner namespace (for offline migration).
func (t *Task) createTargetDV(pvc migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC, size resource.Quantity, labels, annotations map[string]string, sourcePVCName *string) *cdiv1.DataVolume {
	targetPvc := pvc.DestinationPVC

	cleanTargetAnnotations(annotations)
	cleanTargetLabels(labels)
	var source cdiv1.DataVolumeSource
	if sourcePVCName != nil && *sourcePVCName != "" {
		source = cdiv1.DataVolumeSource{
			PVC: &cdiv1.DataVolumeSourcePVC{
				Namespace: t.Owner.Namespace,
				Name:      *sourcePVCName,
			},
		}
	} else {
		source = cdiv1.DataVolumeSource{
			Blank: &cdiv1.DataVolumeBlankImage{},
		}
	}
	dv := &cdiv1.DataVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:        *targetPvc.Name,
			Namespace:   t.Owner.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: cdiv1.DataVolumeSpec{
			Source: &source,
			Storage: &cdiv1.StorageSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: size,
					},
				},
				StorageClassName: targetPvc.StorageClassName,
			},
		},
	}
	if targetPvc.VolumeMode != nil && (*targetPvc.VolumeMode == corev1.PersistentVolumeBlock || *targetPvc.VolumeMode == corev1.PersistentVolumeFilesystem) {
		dv.Spec.Storage.VolumeMode = targetPvc.VolumeMode
	} else if targetPvc.VolumeMode != nil && *targetPvc.VolumeMode == "Auto" {
		dv.Spec.Storage.VolumeMode = nil
	}
	for _, accessMode := range targetPvc.AccessModes {
		// Only set the access mode on the DV if it is set in the MigPlan, otherwise let CDI figure it out.
		if accessMode == migrations.VirtualMachineStorageMigrationPlanAccessMode(corev1.ReadWriteOnce) || accessMode == migrations.VirtualMachineStorageMigrationPlanAccessMode(corev1.ReadWriteMany) || accessMode == migrations.VirtualMachineStorageMigrationPlanAccessMode(corev1.ReadOnlyMany) {
			dv.Spec.Storage.AccessModes = append(dv.Spec.Storage.AccessModes, corev1.PersistentVolumeAccessMode(accessMode))
		}
	}

	// Add the CDI allowClaimAdoption annotation to the DV. This allows the DV to adopt the PVC if it already exists.
	if dv.Annotations == nil {
		dv.Annotations = make(map[string]string)
	}
	dv.Annotations["cdi.kubevirt.io/allowClaimAdoption"] = "true"
	// Add the migration UID label to the DV. This allows the DV to be associated with the migration.
	if dv.Labels == nil {
		dv.Labels = make(map[string]string)
	}
	dv.Labels[migrations.VirtualMachineStorageMigrationUIDLabel] = string(t.Owner.UID)
	dv.Labels[migrations.VirtualMachineStorageMigrationPlanLabel] = naming.GetName(t.Plan.Name, "mig", kvalidation.DNS1035LabelMaxLength)
	dv.Labels[migrations.VirtualMachineStorageMigrationPlanUIDLabel] = string(t.Plan.UID)
	return dv
}

// prepareVMForStorageMigration returns a deep copy of the VM with volume and DataVolumeTemplate
// fields updated to use the plan's target PVCs. It does not set UpdateVolumesStrategy.
func (t *Task) prepareVMForStorageMigration(vm *virtv1.VirtualMachine, planVM migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine) (*virtv1.VirtualMachine, error) {
	if vm == nil || vm.Name == "" {
		return nil, fmt.Errorf("vm is nil or empty")
	}

	planTargetPVCMap := make(map[string]migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC)
	for _, pvc := range planVM.TargetMigrationPVCs {
		planTargetPVCMap[pvc.VolumeName] = pvc
	}

	vmCopy := vm.DeepCopy()

	// Track which volume names we found in spec.template.spec.volumes that are being migrated.
	volumesBeingMigrated := make(map[string]struct{})
	for i, volume := range vm.Spec.Template.Spec.Volumes {
		if planPVC, ok := planTargetPVCMap[volume.Name]; ok {
			volumesBeingMigrated[volume.Name] = struct{}{}
			if volume.PersistentVolumeClaim != nil {
				vmCopy.Spec.Template.Spec.Volumes[i].PersistentVolumeClaim.ClaimName = *planPVC.DestinationPVC.Name
			}
			if volume.DataVolume != nil {
				vmCopy.Spec.Template.Spec.Volumes[i].DataVolume.Name = *planPVC.DestinationPVC.Name
			}
		}
	}

	planPVCNameMap := make(map[string]string)
	for _, pvc := range planVM.SourcePVCs {
		planPVCNameMap[pvc.Name] = pvc.VolumeName
	}

	// Update DataVolumeTemplates only for volumes we found in the spec above.
	for i, dvTemplate := range vmCopy.Spec.DataVolumeTemplates {
		volumeName, ok := planPVCNameMap[dvTemplate.Name]
		if !ok {
			continue
		}

		// Only update if we found this volume in spec.template.spec.volumes and it has a target
		_, inSpec := volumesBeingMigrated[volumeName]
		targetPVC, hasTarget := planTargetPVCMap[volumeName]
		if !inSpec || !hasTarget {
			continue
		}

		vmCopy.Spec.DataVolumeTemplates[i].Name = *targetPVC.DestinationPVC.Name
		if vmCopy.Spec.DataVolumeTemplates[i].Spec.Storage != nil {
			vmCopy.Spec.DataVolumeTemplates[i].Spec.Storage.StorageClassName = targetPVC.DestinationPVC.StorageClassName
		} else if vmCopy.Spec.DataVolumeTemplates[i].Spec.PVC != nil {
			vmCopy.Spec.DataVolumeTemplates[i].Spec.PVC.StorageClassName = targetPVC.DestinationPVC.StorageClassName
		}
	}

	return vmCopy, nil
}

// patchVMIfChanged patches the VM with the modified copy when the copy differs from the original.
func (t *Task) patchVMIfChanged(ctx context.Context, vm, vmCopy *virtv1.VirtualMachine) error {
	if !apiequality.Semantic.DeepEqual(vm, vmCopy) {
		data, err := client.MergeFrom(vm).Data(vmCopy)
		if err != nil {
			return err
		}
		t.Log.V(5).Info("patch", "data", string(data))
		if err := t.Client.Patch(ctx, vmCopy, client.MergeFrom(vm)); err != nil {
			return err
		}
	}
	return nil
}

func (t *Task) updateVMForStorageMigration(ctx context.Context, vm *virtv1.VirtualMachine, planVM migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine) error {
	vmCopy, err := t.prepareVMForStorageMigration(vm, planVM)
	if err != nil {
		return err
	}
	vmCopy.Spec.UpdateVolumesStrategy = ptr.To(virtv1.UpdateVolumesStrategyMigration)
	return t.patchVMIfChanged(ctx, vm, vmCopy)
}

// updateVMForOfflineStorageMigration updates the VM to use the target clone DVs without setting
// UpdateVolumesStrategy. When dvTemplateCloneSources is non-nil, matching DataVolumeTemplates
// have their source changed to a PVC clone so KubeVirt creates the correct DataVolumes.
func (t *Task) updateVMForOfflineStorageMigration(ctx context.Context, vm *virtv1.VirtualMachine, planVM migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine, dvTemplateCloneSources map[string]string) error {
	vmCopy, err := t.prepareVMForStorageMigration(vm, planVM)
	if err != nil {
		return err
	}

	targetMigPVCByName := make(map[string]migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC)
	for _, tp := range planVM.TargetMigrationPVCs {
		if tp.DestinationPVC.Name != nil {
			targetMigPVCByName[*tp.DestinationPVC.Name] = tp
		}
	}

	for i := range vmCopy.Spec.DataVolumeTemplates {
		cloneSourcePVC, migrated := dvTemplateCloneSources[vmCopy.Spec.DataVolumeTemplates[i].Name]
		if !migrated {
			continue
		}
		targetMigPVC, ok := targetMigPVCByName[vmCopy.Spec.DataVolumeTemplates[i].Name]
		if !ok {
			continue
		}
		if err := t.updateDVTemplate(ctx, &vmCopy.Spec.DataVolumeTemplates[i], targetMigPVC, cloneSourcePVC); err != nil {
			return err
		}
	}
	return t.patchVMIfChanged(ctx, vm, vmCopy)
}

// updateDVTemplate mutates a single DataVolumeTemplate to clone from the source PVC,
// applying size, volume mode, access modes, annotations and labels from createTargetDV.
func (t *Task) updateDVTemplate(ctx context.Context, dvt *virtv1.DataVolumeTemplateSpec, targetMigPVC migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC, cloneSourcePVC string) error {
	apiPVC := &corev1.PersistentVolumeClaim{}
	if err := t.Client.Get(ctx, types.NamespacedName{Namespace: t.Owner.Namespace, Name: cloneSourcePVC}, apiPVC); err != nil {
		return err
	}
	size, err := t.determineSourcePVCSize(ctx, apiPVC)
	if err != nil {
		return err
	}

	targetDV := t.createTargetDV(targetMigPVC, size, apiPVC.Labels, apiPVC.Annotations, ptr.To(cloneSourcePVC))

	dvt.Spec.Source = targetDV.Spec.Source
	dvt.Spec.SourceRef = nil
	if dvt.Spec.Storage != nil {
		dvt.Spec.Storage.Resources = targetDV.Spec.Storage.Resources
		dvt.Spec.Storage.VolumeMode = targetDV.Spec.Storage.VolumeMode
		dvt.Spec.Storage.AccessModes = targetDV.Spec.Storage.AccessModes
	} else if dvt.Spec.PVC != nil {
		dvt.Spec.PVC.Resources = targetDV.Spec.Storage.Resources
		dvt.Spec.PVC.VolumeMode = targetDV.Spec.Storage.VolumeMode
		dvt.Spec.PVC.AccessModes = targetDV.Spec.Storage.AccessModes
	}

	if dvt.Annotations == nil {
		dvt.Annotations = make(map[string]string)
	}
	maps.Copy(dvt.Annotations, targetDV.Annotations)
	if dvt.Labels == nil {
		dvt.Labels = make(map[string]string)
	}
	maps.Copy(dvt.Labels, targetDV.Labels)

	return nil
}

// Update the VirtualMachineStorageMigrationPlan to trigger a refresh of virtual machine statuses.
// This is used to ensure that the VirtualMachineStorageMigrationPlan is updated with the latest status of the virtual machines.
// This is done by adding a start time annotation to the plan and then waiting for the plan to refresh.
// The plan controller will put the end time annotation on the plan when the refresh is complete.
// If the end time is after the start time, then the refresh is complete and we can start the live migration.
func (t *Task) refreshReadyVirtualMachines(ctx context.Context) error {
	plan, err := componenthelpers.GetStorageMigrationPlan(ctx, t.Client, t.Owner.Spec.VirtualMachineStorageMigrationPlanRef)
	if err != nil {
		return err
	}
	if plan == nil {
		return fmt.Errorf("plan not found")
	}
	planCopy := plan.DeepCopy()
	// The mig plan reconcile will refresh all the information we want. So in order to force
	// a refresh we just need to touch the plan.
	if planCopy.Annotations == nil {
		planCopy.Annotations = make(map[string]string)
	}
	planCopy.Annotations[storagemigplan.RefreshStartTimeAnnotation] = time.Now().Format(metav1.RFC3339Micro)
	if err := t.Client.Patch(ctx, planCopy, client.MergeFrom(plan)); err != nil {
		return err
	}
	return nil
}

func (t *Task) refreshCompletedVirtualMachines(ctx context.Context) (bool, error) {
	log := logf.FromContext(ctx)
	plan, err := componenthelpers.GetStorageMigrationPlan(ctx, t.Client, t.Owner.Spec.VirtualMachineStorageMigrationPlanRef)
	if err != nil {
		return false, err
	}
	var startTime time.Time
	if startTimeString, ok := plan.Annotations[storagemigplan.RefreshStartTimeAnnotation]; !ok {
		return false, fmt.Errorf("refresh start time not found")
	} else {
		if startTime, err = time.Parse(metav1.RFC3339Micro, startTimeString); err != nil {
			return false, err
		}
	}
	if plan.Status.RefreshEndTime != nil {
		endTime := plan.Status.RefreshEndTime.Time
		if endTime.After(startTime) {
			return true, nil
		}
		log.V(5).Info("refresh not completed", "endTime", endTime, "startTime", startTime)
	} else {
		log.V(5).Info("refresh end time not yet set")
	}
	return false, nil
}

// isOfflineMigrationCompleted returns true when all target DataVolumes for the VM have phase Succeeded.
func (t *Task) isOfflineMigrationCompleted(ctx context.Context, vmName string) (bool, error) {
	planVM := t.getPlanVMByName(vmName)
	if planVM == nil {
		return false, nil
	}
	for _, targetPVC := range planVM.TargetMigrationPVCs {
		dv := &cdiv1.DataVolume{}
		if err := t.Client.Get(ctx, types.NamespacedName{Namespace: t.Owner.Namespace, Name: *targetPVC.DestinationPVC.Name}, dv); err != nil {
			if k8serrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}
		if dv.Status.Phase != cdiv1.Succeeded {
			return false, nil
		}
	}
	return true, nil
}

// isOfflineMigrationWaitingForFirstConsumer returns true when any target DataVolume for the VM
// is waiting for a consumer before population/cloning can begin. That covers both classic CDI
// WaitForFirstConsumer and populator-based PendingPopulation phases used with WFFC storage classes.
// Target DV names are read from the plan spec (immutable during migration) rather than plan status,
// which can transiently drop the VM. A NotFound target DV is skipped; if every target is NotFound
// (DV not created yet or not visible), this returns false and the next PollReQ re-evaluates — so
// OfflineMigrationWaiting may appear a short time after migration creation on slow clusters.
func (t *Task) isOfflineMigrationWaitingForFirstConsumer(ctx context.Context, vmName string) (bool, error) {
	if t.Plan == nil {
		return false, nil
	}
	for _, specVM := range t.Plan.Spec.VirtualMachines {
		if specVM.Name != vmName {
			continue
		}
		for _, targetPVC := range specVM.TargetMigrationPVCs {
			if targetPVC.DestinationPVC.Name == nil || *targetPVC.DestinationPVC.Name == "" {
				continue
			}
			dv := &cdiv1.DataVolume{}
			if err := t.Client.Get(ctx, types.NamespacedName{Namespace: t.Owner.Namespace, Name: *targetPVC.DestinationPVC.Name}, dv); err != nil {
				if k8serrors.IsNotFound(err) {
					continue
				}
				return false, err
			}
			// CDI uses WaitForFirstConsumer without populators, and PendingPopulation when
			// populators populate a WFFC claim. Both mean the halted VM must be started first.
			if dv.Status.Phase == cdiv1.WaitForFirstConsumer || dv.Status.Phase == cdiv1.PendingPopulation {
				return true, nil
			}
		}
		return false, nil
	}
	return false, nil
}

// getPlanVMByName returns the plan VM status for the given VM name from ReadyMigrations or InProgressMigrations.
func (t *Task) getPlanVMByName(vmName string) *migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine {
	for i := range t.Plan.Status.ReadyMigrations {
		if t.Plan.Status.ReadyMigrations[i].Name == vmName {
			return &t.Plan.Status.ReadyMigrations[i]
		}
	}
	for i := range t.Plan.Status.InProgressMigrations {
		if t.Plan.Status.InProgressMigrations[i].Name == vmName {
			return &t.Plan.Status.InProgressMigrations[i]
		}
	}
	return nil
}

func cleanTargetLabels(labels map[string]string) {
	for _, k := range forkliftPlanLabels {
		delete(labels, k)
	}
}

func cleanTargetAnnotations(annotations map[string]string) {
	// Remove annotations indicating the PVC is bound or provisioned
	delete(annotations, "pv.kubernetes.io/bind-completed")
	delete(annotations, "volume.beta.kubernetes.io/storage-provisioner")
	delete(annotations, "pv.kubernetes.io/bound-by-controller")
	delete(annotations, "volume.kubernetes.io/storage-provisioner")
	// Remove clone-related annotations so CDI does not skip host-assisted cloning
	delete(annotations, "k8s.io/CloneRequest")
	delete(annotations, "k8s.io/CloneOf")
	// Remove any cdi related annotations from the PVC
	for k := range annotations {
		if strings.HasPrefix(k, "cdi.kubevirt.io") || strings.HasPrefix(k, "volume.kubernetes.io/selected-node") {
			delete(annotations, k)
		}
	}
}
