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
	"fmt"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	virtv1 "kubevirt.io/api/core/v1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	migrations "kubevirt.io/kubevirt-migration-controller/api/migrationcontroller/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	testVM           = "test-vm"
	testStorageClass = "test-storage-class"
	testVolume       = "test-volume"
	testSourceDV     = "test-source-dv"
	testTargetDV     = "test-target-dv"
	testNamespace    = "test-namespace"
)

// OperationTracker is a client wrapper that records the order of operations.
// This is useful for testing that operations happen in the correct sequence.
type OperationTracker struct {
	client.Client
	Operations []string
	mu         sync.Mutex
}

func (t *OperationTracker) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	t.mu.Lock()
	t.Operations = append(t.Operations, fmt.Sprintf("Patch:%T:%s", obj, obj.GetName()))
	t.mu.Unlock()
	return t.Client.Patch(ctx, obj, patch, opts...)
}

func (t *OperationTracker) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	t.mu.Lock()
	t.Operations = append(t.Operations, fmt.Sprintf("Create:%T:%s", obj, obj.GetName()))
	t.mu.Unlock()
	return t.Client.Create(ctx, obj, opts...)
}

var _ = Describe("StorageMigration VM", func() {
	var (
		controllerReconciler *StorageMigrationReconciler
	)
	ctx := context.Background()

	BeforeEach(func() {
		controllerReconciler = &StorageMigrationReconciler{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
		}
	})

	AfterEach(func() {
		if controllerReconciler != nil {
			CleanupResources(ctx, controllerReconciler.Client)
			controllerReconciler = nil
		}
	})

	It("should return an error if the vm is nil or empty", func() {
		t := &Task{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
		}
		Expect(t.updateVMForStorageMigration(ctx, nil, migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{})).To(MatchError("vm is nil or empty"))
		Expect(t.updateVMForStorageMigration(ctx, &virtv1.VirtualMachine{}, migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{})).To(MatchError("vm is nil or empty"))
	})

	DescribeTable("should update the VM for storage migration with a dv template in the vm", func(datavolumeSpec *cdiv1.DataVolumeSpec) {
		vm := createVirtualMachineWithDVTemplate(datavolumeSpec)
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		t := &Task{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
		}
		planVM := migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{
			SourcePVCs: []migrations.VirtualMachineStorageMigrationPlanSourcePVC{
				{
					VolumeName: testVolume,
					Name:       testSourceDV,
					Namespace:  testNamespace,
					SourcePVC:  corev1.PersistentVolumeClaim{},
				},
			},
			VirtualMachineStorageMigrationPlanVirtualMachine: migrations.VirtualMachineStorageMigrationPlanVirtualMachine{
				Name: testVM,
				TargetMigrationPVCs: []migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC{
					{
						VolumeName: testVolume,
						DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{
							Name:             ptr.To(testTargetDV),
							StorageClassName: ptr.To(testStorageClass),
						},
					},
				},
			},
		}
		Expect(t.updateVMForStorageMigration(ctx, vm, planVM)).To(Succeed())
		UpdatedVM := &virtv1.VirtualMachine{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: testVM}, UpdatedVM)).To(Succeed())
		Expect(UpdatedVM.Spec.UpdateVolumesStrategy).ToNot(BeNil())
		Expect(*UpdatedVM.Spec.UpdateVolumesStrategy).To(Equal(virtv1.UpdateVolumesStrategyMigration))
		Expect(UpdatedVM.Spec.Template.Spec.Volumes).To(HaveLen(1))
		Expect(UpdatedVM.Spec.Template.Spec.Volumes[0].Name).To(Equal(testVolume))
		Expect(UpdatedVM.Spec.Template.Spec.Volumes[0].VolumeSource.DataVolume).ToNot(BeNil())
		Expect(UpdatedVM.Spec.Template.Spec.Volumes[0].VolumeSource.DataVolume.Name).To(Equal(testTargetDV))
		Expect(UpdatedVM.Spec.DataVolumeTemplates).To(HaveLen(1))
		Expect(UpdatedVM.Spec.DataVolumeTemplates[0].Name).To(Equal(testTargetDV))
		if datavolumeSpec.Storage != nil {
			Expect(UpdatedVM.Spec.DataVolumeTemplates[0].Spec.Storage).ToNot(BeNil())
			Expect(UpdatedVM.Spec.DataVolumeTemplates[0].Spec.Storage.StorageClassName).ToNot(BeNil())
			Expect(*UpdatedVM.Spec.DataVolumeTemplates[0].Spec.Storage.StorageClassName).To(Equal(testStorageClass))
		} else if datavolumeSpec.PVC != nil {
			Expect(UpdatedVM.Spec.DataVolumeTemplates[0].Spec.PVC).ToNot(BeNil())
			Expect(UpdatedVM.Spec.DataVolumeTemplates[0].Spec.PVC.StorageClassName).ToNot(BeNil())
			Expect(*UpdatedVM.Spec.DataVolumeTemplates[0].Spec.PVC.StorageClassName).To(Equal(testStorageClass))
		}
	},
		Entry("storage spec", &cdiv1.DataVolumeSpec{
			Storage: &cdiv1.StorageSpec{
				StorageClassName: ptr.To(testStorageClass),
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
			},
		}),
		Entry("pvc spec", &cdiv1.DataVolumeSpec{
			PVC: &corev1.PersistentVolumeClaimSpec{
				StorageClassName: ptr.To(testStorageClass),
				AccessModes: []corev1.PersistentVolumeAccessMode{
					corev1.ReadWriteOnce,
				},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
			},
		}),
	)

	It("should update the VM for offline storage migration without setting UpdateVolumesStrategy", func() {
		vm := createVirtualMachineWithDVTemplate(&cdiv1.DataVolumeSpec{
			Storage: &cdiv1.StorageSpec{
				StorageClassName: ptr.To(testStorageClass),
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
			},
		})
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		t := &Task{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
		}
		planVM := migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{
			SourcePVCs: []migrations.VirtualMachineStorageMigrationPlanSourcePVC{
				{
					VolumeName: testVolume,
					Name:       testSourceDV,
					Namespace:  testNamespace,
					SourcePVC:  corev1.PersistentVolumeClaim{},
				},
			},
			VirtualMachineStorageMigrationPlanVirtualMachine: migrations.VirtualMachineStorageMigrationPlanVirtualMachine{
				Name: testVM,
				TargetMigrationPVCs: []migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC{
					{
						VolumeName: testVolume,
						DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{
							Name:             ptr.To(testTargetDV),
							StorageClassName: ptr.To(testStorageClass),
						},
					},
				},
			},
		}
		Expect(t.updateVMForOfflineStorageMigration(ctx, vm, planVM, map[string]string{})).To(Succeed())
		updatedVM := &virtv1.VirtualMachine{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: testVM}, updatedVM)).To(Succeed())
		Expect(updatedVM.Spec.UpdateVolumesStrategy).To(BeNil())
		Expect(updatedVM.Spec.Template.Spec.Volumes).To(HaveLen(1))
		Expect(updatedVM.Spec.Template.Spec.Volumes[0].VolumeSource.DataVolume).ToNot(BeNil())
		Expect(updatedVM.Spec.Template.Spec.Volumes[0].VolumeSource.DataVolume.Name).To(Equal(testTargetDV))
	})

	DescribeTable("should enrich DVTemplate with clone source during offline migration",
		func(dvSpec *cdiv1.DataVolumeSpec, existingAnnotations map[string]string, existingLabels map[string]string) {
			sourcePVC := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testSourceDV,
					Namespace: testNamespace,
				},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceStorage: resource.MustParse("5Gi"),
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, sourcePVC)).To(Succeed())

			vm := &virtv1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testVM,
					Namespace: testNamespace,
				},
				Spec: virtv1.VirtualMachineSpec{
					DataVolumeTemplates: []virtv1.DataVolumeTemplateSpec{
						{
							ObjectMeta: metav1.ObjectMeta{
								Name:        testSourceDV,
								Annotations: existingAnnotations,
								Labels:      existingLabels,
							},
							Spec: *dvSpec,
						},
					},
					Template: &virtv1.VirtualMachineInstanceTemplateSpec{
						Spec: virtv1.VirtualMachineInstanceSpec{
							Volumes: []virtv1.Volume{
								{
									Name: testVolume,
									VolumeSource: virtv1.VolumeSource{
										DataVolume: &virtv1.DataVolumeSource{Name: testSourceDV},
									},
								},
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())

			t := &Task{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Log:    logf.Log.WithName("test"),
				Owner: &migrations.VirtualMachineStorageMigration{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-migration",
						Namespace: testNamespace,
						UID:       "test-migration-uid",
					},
				},
				Plan: &migrations.VirtualMachineStorageMigrationPlan{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-plan",
						Namespace: testNamespace,
						UID:       "test-plan-uid",
					},
				},
			}

			planVM := migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{
				VirtualMachineStorageMigrationPlanVirtualMachine: migrations.VirtualMachineStorageMigrationPlanVirtualMachine{
					Name: testVM,
					TargetMigrationPVCs: []migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC{
						{
							VolumeName: testVolume,
							DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{
								Name:             ptr.To(testTargetDV),
								StorageClassName: ptr.To(testStorageClass),
							},
						},
					},
				},
				SourcePVCs: []migrations.VirtualMachineStorageMigrationPlanSourcePVC{
					{
						VolumeName: testVolume,
						Name:       testSourceDV,
						Namespace:  testNamespace,
						SourcePVC:  *sourcePVC,
					},
				},
			}

			dvTemplateCloneSources := map[string]string{
				testTargetDV: testSourceDV,
			}

			Expect(t.updateVMForOfflineStorageMigration(ctx, vm, planVM, dvTemplateCloneSources)).To(Succeed())

			updatedVM := &virtv1.VirtualMachine{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: testVM}, updatedVM)).To(Succeed())

			Expect(updatedVM.Spec.DataVolumeTemplates).To(HaveLen(1))
			dvt := updatedVM.Spec.DataVolumeTemplates[0]
			Expect(dvt.Name).To(Equal(testTargetDV))

			// Source should be overwritten to PVC clone
			Expect(dvt.Spec.Source).ToNot(BeNil())
			Expect(dvt.Spec.Source.PVC).ToNot(BeNil())
			Expect(dvt.Spec.Source.PVC.Name).To(Equal(testSourceDV))
			Expect(dvt.Spec.Source.PVC.Namespace).To(Equal(testNamespace))
			Expect(dvt.Spec.SourceRef).To(BeNil())

			// Size should be set from the source PVC
			expectedSize := resource.MustParse("5Gi")
			if dvSpec.Storage != nil {
				Expect(dvt.Spec.Storage.Resources.Requests[corev1.ResourceStorage]).To(Equal(expectedSize))
			} else if dvSpec.PVC != nil {
				Expect(dvt.Spec.PVC.Resources.Requests[corev1.ResourceStorage]).To(Equal(expectedSize))
			}

			// Annotations should include allowClaimAdoption (and preserve existing ones)
			Expect(dvt.Annotations).To(HaveKeyWithValue("cdi.kubevirt.io/allowClaimAdoption", "true"))
			for k, v := range existingAnnotations {
				Expect(dvt.Annotations).To(HaveKeyWithValue(k, v))
			}

			// Labels should include migration labels (and preserve existing ones)
			Expect(dvt.Labels).To(HaveKeyWithValue(migrations.VirtualMachineStorageMigrationUIDLabel, "test-migration-uid"))
			Expect(dvt.Labels).To(HaveKeyWithValue(migrations.VirtualMachineStorageMigrationPlanUIDLabel, "test-plan-uid"))
			for k, v := range existingLabels {
				Expect(dvt.Labels).To(HaveKeyWithValue(k, v))
			}

			Expect(updatedVM.Spec.UpdateVolumesStrategy).To(BeNil())
		},
		Entry("storage spec, Source, nil annotations, nil labels",
			&cdiv1.DataVolumeSpec{
				Source:  &cdiv1.DataVolumeSource{Blank: &cdiv1.DataVolumeBlankImage{}},
				Storage: &cdiv1.StorageSpec{Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}},
			},
			nil, nil,
		),
		Entry("storage spec, SourceRef, nil annotations, nil labels",
			&cdiv1.DataVolumeSpec{
				SourceRef: &cdiv1.DataVolumeSourceRef{Kind: "DataSource", Name: "my-datasource"},
				Storage:   &cdiv1.StorageSpec{Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}},
			},
			nil, nil,
		),
		Entry("pvc spec, Source, nil annotations, nil labels",
			&cdiv1.DataVolumeSpec{
				Source: &cdiv1.DataVolumeSource{Blank: &cdiv1.DataVolumeBlankImage{}},
				PVC:    &corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}},
			},
			nil, nil,
		),
		Entry("pvc spec, SourceRef, nil annotations, nil labels",
			&cdiv1.DataVolumeSpec{
				SourceRef: &cdiv1.DataVolumeSourceRef{Kind: "DataSource", Name: "my-datasource"},
				PVC:       &corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}},
			},
			nil, nil,
		),
		Entry("storage spec, Source, existing annotations, nil labels",
			&cdiv1.DataVolumeSpec{
				Source:  &cdiv1.DataVolumeSource{Blank: &cdiv1.DataVolumeBlankImage{}},
				Storage: &cdiv1.StorageSpec{Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}},
			},
			map[string]string{"existing-annotation": "value"}, nil,
		),
		Entry("storage spec, Source, nil annotations, existing labels",
			&cdiv1.DataVolumeSpec{
				Source:  &cdiv1.DataVolumeSource{Blank: &cdiv1.DataVolumeBlankImage{}},
				Storage: &cdiv1.StorageSpec{Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}},
			},
			nil, map[string]string{"existing-label": "value"},
		),
		Entry("storage spec, Source, existing annotations, existing labels",
			&cdiv1.DataVolumeSpec{
				Source:  &cdiv1.DataVolumeSource{Blank: &cdiv1.DataVolumeBlankImage{}},
				Storage: &cdiv1.StorageSpec{Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}},
			},
			map[string]string{"existing-annotation": "value"}, map[string]string{"existing-label": "value"},
		),
	)

	It("should return an error if the vm is nil or empty for offline update", func() {
		t := &Task{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
		}
		Expect(t.updateVMForOfflineStorageMigration(ctx, nil, migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{}, nil)).To(MatchError("vm is nil or empty"))
		Expect(t.updateVMForOfflineStorageMigration(ctx, &virtv1.VirtualMachine{}, migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{}, nil)).To(MatchError("vm is nil or empty"))
	})

	DescribeTable("should handle migration with hotplugged volumes and DataVolumeTemplates",
		func(isLiveMigration bool, regularDVTargetName, hotplugDVTargetName string) {
			// Scenario: VM has a regular disk with DVTemplate + hotplugged disk without DVTemplate
			// Both are being migrated. The hotplugged volume is in spec.template.spec.volumes
			// with hotpluggable:true, but has NO DataVolumeTemplate entry.
			vm := &virtv1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testVM,
					Namespace: testNamespace,
				},
				Spec: virtv1.VirtualMachineSpec{
					DataVolumeTemplates: []virtv1.DataVolumeTemplateSpec{
						{
							ObjectMeta: metav1.ObjectMeta{
								Name: "regular-dv",
							},
							Spec: cdiv1.DataVolumeSpec{
								Storage: &cdiv1.StorageSpec{
									StorageClassName: ptr.To("old-sc"),
									Resources: corev1.VolumeResourceRequirements{
										Requests: corev1.ResourceList{
											corev1.ResourceStorage: resource.MustParse("1Gi"),
										},
									},
								},
							},
						},
						// No DVTemplate for hotplugged volume!
					},
					Template: &virtv1.VirtualMachineInstanceTemplateSpec{
						Spec: virtv1.VirtualMachineInstanceSpec{
							Volumes: []virtv1.Volume{
								{
									Name: "disk0",
									VolumeSource: virtv1.VolumeSource{
										DataVolume: &virtv1.DataVolumeSource{
											Name: "regular-dv",
										},
									},
								},
								{
									Name: "hotplug-disk",
									VolumeSource: virtv1.VolumeSource{
										DataVolume: &virtv1.DataVolumeSource{
											Name:         "hotplug-dv",
											Hotpluggable: true, // Hotplugged!
										},
									},
								},
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())

			t := &Task{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			// Migration plan includes BOTH volumes with target names already populated
			// (as the plan controller would have done, either from explicit names or generated from suffix)
			planVM := migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{
				SourcePVCs: []migrations.VirtualMachineStorageMigrationPlanSourcePVC{
					{
						VolumeName: "disk0",
						Name:       "regular-dv",
						Namespace:  testNamespace,
						SourcePVC:  corev1.PersistentVolumeClaim{},
					},
					{
						VolumeName: "hotplug-disk",
						Name:       "hotplug-dv",
						Namespace:  testNamespace,
						SourcePVC:  corev1.PersistentVolumeClaim{},
					},
				},
				VirtualMachineStorageMigrationPlanVirtualMachine: migrations.VirtualMachineStorageMigrationPlanVirtualMachine{
					Name: testVM,
					TargetMigrationPVCs: []migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC{
						{
							VolumeName: "disk0",
							DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{
								Name:             ptr.To(regularDVTargetName),
								StorageClassName: ptr.To("new-sc"),
							},
						},
						{
							VolumeName: "hotplug-disk",
							DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{
								Name:             ptr.To(hotplugDVTargetName),
								StorageClassName: ptr.To("new-sc"),
							},
						},
					},
				},
			}

			// Call the appropriate update function based on migration type
			// This should succeed without triggering the KubeVirt webhook error
			if isLiveMigration {
				Expect(t.updateVMForStorageMigration(ctx, vm, planVM)).To(Succeed())
			} else {
				Expect(t.updateVMForOfflineStorageMigration(ctx, vm, planVM, map[string]string{})).To(Succeed())
			}

			updatedVM := &virtv1.VirtualMachine{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: testVM}, updatedVM)).To(Succeed())

			// Verify volumes are updated
			Expect(updatedVM.Spec.Template.Spec.Volumes).To(HaveLen(2))

			// Regular volume should point to new DV
			Expect(updatedVM.Spec.Template.Spec.Volumes[0].Name).To(Equal("disk0"))
			Expect(updatedVM.Spec.Template.Spec.Volumes[0].VolumeSource.DataVolume.Name).To(Equal(regularDVTargetName))

			// Hotplugged volume should point to new DV and preserve hotpluggable flag
			Expect(updatedVM.Spec.Template.Spec.Volumes[1].Name).To(Equal("hotplug-disk"))
			Expect(updatedVM.Spec.Template.Spec.Volumes[1].VolumeSource.DataVolume.Name).To(Equal(hotplugDVTargetName))
			Expect(updatedVM.Spec.Template.Spec.Volumes[1].VolumeSource.DataVolume.Hotpluggable).To(BeTrue())

			// CRITICAL: Verify DVTemplate behavior
			// Only the regular volume's DVTemplate should be updated
			// The hotplugged volume never had a DVTemplate, so there's nothing to update
			Expect(updatedVM.Spec.DataVolumeTemplates).To(HaveLen(1))
			Expect(updatedVM.Spec.DataVolumeTemplates[0].Name).To(Equal(regularDVTargetName))
			Expect(updatedVM.Spec.DataVolumeTemplates[0].Spec.Storage.StorageClassName).To(Equal(ptr.To("new-sc")))

			// CRITICAL: Verify UpdateVolumesStrategy based on migration type
			if isLiveMigration {
				Expect(updatedVM.Spec.UpdateVolumesStrategy).ToNot(BeNil())
				Expect(*updatedVM.Spec.UpdateVolumesStrategy).To(Equal(virtv1.UpdateVolumesStrategyMigration))
			} else {
				Expect(updatedVM.Spec.UpdateVolumesStrategy).To(BeNil())
			}
		},
		Entry("offline: both volumes have explicit target names",
			false, "regular-dv-new", "hotplug-dv-new"),
		Entry("offline: regular volume has explicit name, hotplug uses generated suffix name",
			false, "regular-dv-new", "hotplug-dv-mig-abcd"),
		Entry("offline: regular volume uses generated suffix name, hotplug has explicit name",
			false, "regular-dv-mig-xyz9", "hotplug-dv-new"),
		Entry("offline: both volumes use generated suffix names",
			false, "regular-dv-mig-1234", "hotplug-dv-mig-1234"),
		Entry("live: both volumes have explicit target names",
			true, "regular-dv-new", "hotplug-dv-new"),
		Entry("live: regular volume has explicit name, hotplug uses generated suffix name",
			true, "regular-dv-new", "hotplug-dv-mig-abcd"),
		Entry("live: regular volume uses generated suffix name, hotplug has explicit name",
			true, "regular-dv-mig-xyz9", "hotplug-dv-new"),
		Entry("live: both volumes use generated suffix names",
			true, "regular-dv-mig-1234", "hotplug-dv-mig-1234"),
	)
})

var _ = Describe("StorageMigration offline completion and getPlanVMByName", func() {
	ctx := context.Background()

	AfterEach(func() {
		CleanupResources(ctx, k8sClient)
	})

	It("getPlanVMByName returns plan VM from ReadyMigrations and InProgressMigrations", func() {
		t := &Task{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			Plan: &migrations.VirtualMachineStorageMigrationPlan{
				Status: migrations.VirtualMachineStorageMigrationPlanStatus{
					ReadyMigrations: []migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{
						{VirtualMachineStorageMigrationPlanVirtualMachine: migrations.VirtualMachineStorageMigrationPlanVirtualMachine{Name: "ready-vm"}},
					},
					InProgressMigrations: []migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{
						{VirtualMachineStorageMigrationPlanVirtualMachine: migrations.VirtualMachineStorageMigrationPlanVirtualMachine{Name: "inprogress-vm"}},
					},
				},
			},
		}
		Expect(t.getPlanVMByName("ready-vm")).ToNot(BeNil())
		Expect(t.getPlanVMByName("ready-vm").Name).To(Equal("ready-vm"))
		Expect(t.getPlanVMByName("inprogress-vm")).ToNot(BeNil())
		Expect(t.getPlanVMByName("inprogress-vm").Name).To(Equal("inprogress-vm"))
		Expect(t.getPlanVMByName("missing-vm")).To(BeNil())
	})

	It("isOfflineMigrationCompleted returns false when not all target DVs are Succeeded", func() {
		t := &Task{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			Log:    logf.Log.WithName("test"),
			Owner:  &migrations.VirtualMachineStorageMigration{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace}},
			Plan: &migrations.VirtualMachineStorageMigrationPlan{
				Status: migrations.VirtualMachineStorageMigrationPlanStatus{
					ReadyMigrations: []migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{
						{
							VirtualMachineStorageMigrationPlanVirtualMachine: migrations.VirtualMachineStorageMigrationPlanVirtualMachine{
								Name: testVM,
								TargetMigrationPVCs: []migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC{
									{DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{Name: ptr.To(testTargetDV)}},
								},
							},
						},
					},
				},
			},
		}
		dv := &cdiv1.DataVolume{
			ObjectMeta: metav1.ObjectMeta{Name: testTargetDV, Namespace: testNamespace},
			Spec: cdiv1.DataVolumeSpec{
				Source: &cdiv1.DataVolumeSource{PVC: &cdiv1.DataVolumeSourcePVC{Namespace: testNamespace, Name: "source-pvc"}},
				Storage: &cdiv1.StorageSpec{
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
					},
				},
			},
			Status: cdiv1.DataVolumeStatus{Phase: cdiv1.Pending},
		}
		Expect(k8sClient.Create(ctx, dv)).To(Succeed())
		completed, err := t.isOfflineMigrationCompleted(ctx, testVM)
		Expect(err).NotTo(HaveOccurred())
		Expect(completed).To(BeFalse())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: testTargetDV}, dv)).To(Succeed())
		dv.Status.Phase = cdiv1.Succeeded
		Expect(k8sClient.Status().Update(ctx, dv)).To(Succeed())
		completed, err = t.isOfflineMigrationCompleted(ctx, testVM)
		Expect(err).NotTo(HaveOccurred())
		Expect(completed).To(BeTrue())
	})

	It("isOfflineMigrationCompleted returns true when target DV is in WaitForFirstConsumer phase", func() {
		t := &Task{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			Log:    logf.Log.WithName("test"),
			Owner:  &migrations.VirtualMachineStorageMigration{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace}},
			Plan: &migrations.VirtualMachineStorageMigrationPlan{
				Status: migrations.VirtualMachineStorageMigrationPlanStatus{
					ReadyMigrations: []migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{
						{
							VirtualMachineStorageMigrationPlanVirtualMachine: migrations.VirtualMachineStorageMigrationPlanVirtualMachine{
								Name: testVM,
								TargetMigrationPVCs: []migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC{
									{DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{Name: ptr.To(testTargetDV)}},
								},
							},
						},
					},
				},
			},
		}
		dv := &cdiv1.DataVolume{
			ObjectMeta: metav1.ObjectMeta{Name: testTargetDV, Namespace: testNamespace},
			Spec: cdiv1.DataVolumeSpec{
				Source: &cdiv1.DataVolumeSource{PVC: &cdiv1.DataVolumeSourcePVC{Namespace: testNamespace, Name: "source-pvc"}},
				Storage: &cdiv1.StorageSpec{
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
					},
				},
			},
			Status: cdiv1.DataVolumeStatus{Phase: cdiv1.Pending},
		}
		Expect(k8sClient.Create(ctx, dv)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: testTargetDV}, dv)).To(Succeed())
		dv.Status.Phase = cdiv1.WaitForFirstConsumer
		Expect(k8sClient.Status().Update(ctx, dv)).To(Succeed())
		completed, err := t.isOfflineMigrationCompleted(ctx, testVM)
		Expect(err).NotTo(HaveOccurred())
		Expect(completed).To(BeTrue())
	})

	It("isOfflineMigrationCompleted returns false when target DV has blank source", func() {
		t := &Task{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			Log:    logf.Log.WithName("test"),
			Owner:  &migrations.VirtualMachineStorageMigration{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace}},
			Plan: &migrations.VirtualMachineStorageMigrationPlan{
				Status: migrations.VirtualMachineStorageMigrationPlanStatus{
					ReadyMigrations: []migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{
						{
							VirtualMachineStorageMigrationPlanVirtualMachine: migrations.VirtualMachineStorageMigrationPlanVirtualMachine{
								Name: testVM,
								TargetMigrationPVCs: []migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC{
									{DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{Name: ptr.To(testTargetDV)}},
								},
							},
						},
					},
				},
			},
		}
		dv := &cdiv1.DataVolume{
			ObjectMeta: metav1.ObjectMeta{Name: testTargetDV, Namespace: testNamespace},
			Spec: cdiv1.DataVolumeSpec{
				Source: &cdiv1.DataVolumeSource{Blank: &cdiv1.DataVolumeBlankImage{}},
				Storage: &cdiv1.StorageSpec{
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
					},
				},
			},
			Status: cdiv1.DataVolumeStatus{Phase: cdiv1.Succeeded},
		}
		Expect(k8sClient.Create(ctx, dv)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: testTargetDV}, dv)).To(Succeed())
		dv.Status.Phase = cdiv1.Succeeded
		Expect(k8sClient.Status().Update(ctx, dv)).To(Succeed())
		completed, err := t.isOfflineMigrationCompleted(ctx, testVM)
		Expect(err).NotTo(HaveOccurred())
		Expect(completed).To(BeFalse())
	})

	It("isOfflineMigrationCompleted returns false when plan VM is not found", func() {
		t := &Task{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			Owner:  &migrations.VirtualMachineStorageMigration{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace}},
			Plan:   &migrations.VirtualMachineStorageMigrationPlan{Status: migrations.VirtualMachineStorageMigrationPlanStatus{}},
		}
		completed, err := t.isOfflineMigrationCompleted(ctx, "no-such-vm")
		Expect(err).NotTo(HaveOccurred())
		Expect(completed).To(BeFalse())
	})
})

var _ = Describe("StorageMigration DV labels", func() {
	ctx := context.Background()

	AfterEach(func() {
		CleanupResources(ctx, k8sClient)
	})

	DescribeTable("should add the correct labels to the DV respecting max length", func(planName string) {
		t := &Task{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			Log:    logf.Log.WithName("test"),
			Owner: &migrations.VirtualMachineStorageMigration{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-migration",
					Namespace: testNamespace,
					UID:       types.UID("test-uid-migration"),
				},
			},
			Plan: &migrations.VirtualMachineStorageMigrationPlan{
				ObjectMeta: metav1.ObjectMeta{
					Name:      planName,
					Namespace: testNamespace,
					UID:       types.UID("test-uid-plan"),
				},
			},
		}
		dvSpec := &cdiv1.DataVolumeSpec{
			Source: &cdiv1.DataVolumeSource{Snapshot: &cdiv1.DataVolumeSourceSnapshot{}},
			Storage: &cdiv1.StorageSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("5Gi"),
					},
				},
			},
		}
		vm := createVirtualMachineWithDVTemplate(dvSpec)
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		sourceDV := &cdiv1.DataVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testSourceDV,
				Namespace: testNamespace,
			},
			Spec: *dvSpec,
		}
		Expect(k8sClient.Create(ctx, sourceDV)).To(Succeed())

		sourcePVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testSourceDV,
				Namespace: testNamespace,
				Labels: map[string]string{
					"test": "label",
				},
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: "cdi.kubevirt.io/v1beta1",
						Kind:       "DataVolume",
						Name:       testSourceDV,
						UID:        sourceDV.UID,
					},
				},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				VolumeMode:  ptr.To(corev1.PersistentVolumeFilesystem),
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, sourcePVC)).To(Succeed())

		planVM := migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{
			VirtualMachineStorageMigrationPlanVirtualMachine: migrations.VirtualMachineStorageMigrationPlanVirtualMachine{
				Name: testVM,
				TargetMigrationPVCs: []migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC{
					{
						VolumeName: testVolume,
						DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{
							Name:             ptr.To(testTargetDV),
							StorageClassName: ptr.To(testStorageClass),
						},
					},
				},
			},
			SourcePVCs: []migrations.VirtualMachineStorageMigrationPlanSourcePVC{
				{
					VolumeName: testVolume,
					Name:       testSourceDV,
					Namespace:  testNamespace,
					SourcePVC:  *sourcePVC,
				},
			},
		}
		Expect(t.liveMigrateVM(ctx, planVM)).To(Succeed())

		targetDV := &cdiv1.DataVolume{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: testTargetDV}, targetDV)).To(Succeed())
		Expect(targetDV.Labels).ToNot(ContainElement(
			WithTransform(func(s string) int { return len(s) },
				BeNumerically(">", kvalidation.DNS1035LabelMaxLength))), "one of the label values is longer than the max k8s allowed length")
		Expect(targetDV.Labels).To(HaveKeyWithValue(migrations.VirtualMachineStorageMigrationPlanUIDLabel, string(t.Plan.UID)))
	},
		Entry("short plan name", "test-plan"),
		Entry("max length plan name", strings.Repeat("a", kvalidation.DNS1035LabelMaxLength+1)),
	)
})

var _ = Describe("StorageMigration target DV ownership", func() {
	ctx := context.Background()

	AfterEach(func() {
		CleanupResources(ctx, k8sClient)
	})

	// A VM with a bare PVC (no DataVolume/DataVolumeTemplate) is storage-migrated. The target DV must be owned by
	// the VM; otherwise it has no owner at all and external cleanup may delete the ownerless DV/PVC causing data loss.
	It("should own the target DV by the VM when migrating a bare PVC with no DataVolume", func() {
		t := &Task{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			Log:    logf.Log.WithName("test"),
			Owner: &migrations.VirtualMachineStorageMigration{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-migration",
					Namespace: testNamespace,
					UID:       types.UID("test-uid-migration"),
				},
			},
			Plan: &migrations.VirtualMachineStorageMigrationPlan{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-plan",
					Namespace: testNamespace,
					UID:       types.UID("test-uid-plan"),
				},
			},
		}

		vm := &virtv1.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testVM,
				Namespace: testNamespace,
			},
			Spec: virtv1.VirtualMachineSpec{
				Template: &virtv1.VirtualMachineInstanceTemplateSpec{
					Spec: virtv1.VirtualMachineInstanceSpec{
						Volumes: []virtv1.Volume{
							{
								Name: testVolume,
								VolumeSource: virtv1.VolumeSource{
									PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
										PersistentVolumeClaimVolumeSource: corev1.PersistentVolumeClaimVolumeSource{
											ClaimName: testSourceDV,
										},
									},
								},
							},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())

		// A bare source PVC owned by the VM (no DataVolume owner reference).
		sourcePVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testSourceDV,
				Namespace: testNamespace,
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: virtv1.GroupVersion.String(),
						Kind:       virtv1.VirtualMachineGroupVersionKind.Kind,
						Name:       vm.Name,
						UID:        vm.UID,
					},
				},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				VolumeMode:  ptr.To(corev1.PersistentVolumeFilesystem),
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, sourcePVC)).To(Succeed())

		planVM := migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{
			VirtualMachineStorageMigrationPlanVirtualMachine: migrations.VirtualMachineStorageMigrationPlanVirtualMachine{
				Name: testVM,
				TargetMigrationPVCs: []migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC{
					{
						VolumeName: testVolume,
						DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{
							Name:             ptr.To(testTargetDV),
							StorageClassName: ptr.To(testStorageClass),
						},
					},
				},
			},
			SourcePVCs: []migrations.VirtualMachineStorageMigrationPlanSourcePVC{
				{
					VolumeName: testVolume,
					Name:       testSourceDV,
					Namespace:  testNamespace,
				},
			},
		}
		Expect(t.liveMigrateVM(ctx, planVM)).To(Succeed())

		targetDV := &cdiv1.DataVolume{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: testTargetDV}, targetDV)).To(Succeed())
		Expect(targetDV.OwnerReferences).To(ContainElement(SatisfyAll(
			HaveField("APIVersion", virtv1.GroupVersion.String()),
			HaveField("Kind", virtv1.VirtualMachineGroupVersionKind.Kind),
			HaveField("Name", testVM),
			HaveField("UID", vm.UID),
		)), "the target DV should be owned by the VM otherwise external cleanup may delete the ownerless DV/PVC causing data loss")
	})

	// When the source PVC was not VM-owned, the target DV must not be given a VM owner reference: we preserve the
	// original ownership rather than imposing a new relationship.
	It("should not own the target DV by the VM when the source PVC was not VM-owned", func() {
		t := &Task{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			Log:    logf.Log.WithName("test"),
			Owner: &migrations.VirtualMachineStorageMigration{
				ObjectMeta: metav1.ObjectMeta{Name: "test-migration", Namespace: testNamespace, UID: types.UID("test-uid-migration")},
			},
			Plan: &migrations.VirtualMachineStorageMigrationPlan{
				ObjectMeta: metav1.ObjectMeta{Name: "test-plan", Namespace: testNamespace, UID: types.UID("test-uid-plan")},
			},
		}

		vm := &virtv1.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{Name: testVM, Namespace: testNamespace},
			Spec: virtv1.VirtualMachineSpec{
				Template: &virtv1.VirtualMachineInstanceTemplateSpec{
					Spec: virtv1.VirtualMachineInstanceSpec{
						Volumes: []virtv1.Volume{
							{
								Name: testVolume,
								VolumeSource: virtv1.VolumeSource{
									PersistentVolumeClaim: &virtv1.PersistentVolumeClaimVolumeSource{
										PersistentVolumeClaimVolumeSource: corev1.PersistentVolumeClaimVolumeSource{ClaimName: testSourceDV},
									},
								},
							},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())

		// A source PVC with no owner references (not VM-owned).
		sourcePVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: testSourceDV, Namespace: testNamespace},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				VolumeMode:  ptr.To(corev1.PersistentVolumeFilesystem),
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
				},
			},
		}
		Expect(k8sClient.Create(ctx, sourcePVC)).To(Succeed())

		planVM := migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{
			VirtualMachineStorageMigrationPlanVirtualMachine: migrations.VirtualMachineStorageMigrationPlanVirtualMachine{
				Name: testVM,
				TargetMigrationPVCs: []migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC{
					{
						VolumeName: testVolume,
						DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{
							Name:             ptr.To(testTargetDV),
							StorageClassName: ptr.To(testStorageClass),
						},
					},
				},
			},
			SourcePVCs: []migrations.VirtualMachineStorageMigrationPlanSourcePVC{
				{VolumeName: testVolume, Name: testSourceDV, Namespace: testNamespace},
			},
		}
		Expect(t.liveMigrateVM(ctx, planVM)).To(Succeed())

		targetDV := &cdiv1.DataVolume{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: testTargetDV}, targetDV)).To(Succeed())
		Expect(targetDV.OwnerReferences).ToNot(ContainElement(
			HaveField("Kind", virtv1.VirtualMachineGroupVersionKind.Kind),
		), "the target DV should not be VM-owned when the source PVC was not VM-owned")
	})
})

func createVirtualMachineWithDVTemplate(datavolumeSpec *cdiv1.DataVolumeSpec) *virtv1.VirtualMachine {
	return &virtv1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testVM,
			Namespace: testNamespace,
		},
		Spec: virtv1.VirtualMachineSpec{
			DataVolumeTemplates: []virtv1.DataVolumeTemplateSpec{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: testSourceDV,
					},
					Spec: *datavolumeSpec,
				},
			},
			Template: &virtv1.VirtualMachineInstanceTemplateSpec{
				Spec: virtv1.VirtualMachineInstanceSpec{
					Volumes: []virtv1.Volume{
						{
							Name: testVolume,
							VolumeSource: virtv1.VolumeSource{
								DataVolume: &virtv1.DataVolumeSource{
									Name: testSourceDV,
								},
							},
						},
					},
				},
			},
		},
	}
}

var _ = Describe("StorageMigration DV Size Determination", func() {
	var (
		t *Task
	)
	ctx := context.Background()

	BeforeEach(func() {
		t = &Task{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			Log:    logf.Log.WithName("test"),
			Owner: &migrations.VirtualMachineStorageMigration{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-migration",
					Namespace: testNamespace,
					UID:       types.UID("test-uid"),
				},
			},
			Plan: &migrations.VirtualMachineStorageMigrationPlan{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-plan",
					Namespace: testNamespace,
				},
			},
		}
	})

	AfterEach(func() {
		CleanupResources(ctx, k8sClient)
	})

	DescribeTable("should determine correct size for target DV based on source PVC and DV",
		func(pvcVolumeMode *corev1.PersistentVolumeMode, pvcCapacity, expectedSize resource.Quantity) {
			dvSpec := &cdiv1.DataVolumeSpec{
				Source: &cdiv1.DataVolumeSource{Snapshot: &cdiv1.DataVolumeSourceSnapshot{}},
				Storage: &cdiv1.StorageSpec{
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceStorage: resource.MustParse("5Gi"),
						},
					},
				},
			}
			vm := createVirtualMachineWithDVTemplate(dvSpec)
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			sourceDV := &cdiv1.DataVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testSourceDV,
					Namespace: testNamespace,
				},
				Spec: *dvSpec,
			}
			Expect(k8sClient.Create(ctx, sourceDV)).To(Succeed())

			sourcePVC := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testSourceDV,
					Namespace: testNamespace,
					Labels: map[string]string{
						"test": "label",
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "cdi.kubevirt.io/v1beta1",
							Kind:       "DataVolume",
							Name:       testSourceDV,
							UID:        sourceDV.UID,
						},
					},
				},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					VolumeMode:  pvcVolumeMode,
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceStorage: resource.MustParse("1Gi"),
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, sourcePVC)).To(Succeed())
			sourcePVC.Status.Capacity = corev1.ResourceList{
				corev1.ResourceStorage: pvcCapacity,
			}
			Expect(k8sClient.Status().Update(ctx, sourcePVC)).To(Succeed())

			// ObjectMeta is pruned on the embedded corev1.PersistentVolumeClaim in the planVM
			// Simulate here as well
			prunedSourcePVC := sourcePVC.DeepCopy()
			prunedSourcePVC.ObjectMeta = metav1.ObjectMeta{}

			planVM := migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{
				VirtualMachineStorageMigrationPlanVirtualMachine: migrations.VirtualMachineStorageMigrationPlanVirtualMachine{
					Name: testVM,
					TargetMigrationPVCs: []migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC{
						{
							VolumeName: testVolume,
							DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{
								Name:             ptr.To(testTargetDV),
								StorageClassName: ptr.To(testStorageClass),
							},
						},
					},
				},
				SourcePVCs: []migrations.VirtualMachineStorageMigrationPlanSourcePVC{
					{
						VolumeName: testVolume,
						Name:       testSourceDV,
						Namespace:  testNamespace,
						SourcePVC:  *prunedSourcePVC,
					},
				},
			}
			Expect(t.liveMigrateVM(ctx, planVM)).To(Succeed())

			targetDV := &cdiv1.DataVolume{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: testTargetDV}, targetDV)).To(Succeed())
			Expect(targetDV.Spec.Storage).ToNot(BeNil())
			actualSize := targetDV.Spec.Storage.Resources.Requests[corev1.ResourceStorage]
			Expect(actualSize.Cmp(expectedSize)).To(Equal(0), "target DV expected size %s but got %s", expectedSize.String(), actualSize.String())
			Expect(targetDV.Labels).To(HaveKeyWithValue("test", "label"))
		},
		Entry("DV with Storage spec and Filesystem PVC uses DV storage request size",
			ptr.To(corev1.PersistentVolumeFilesystem),
			resource.MustParse("10Gi"),
			resource.MustParse("5Gi"),
		),
		Entry("DV with Storage spec and Block PVC uses PVC status capacity",
			ptr.To(corev1.PersistentVolumeBlock),
			resource.MustParse("10Gi"),
			resource.MustParse("10Gi"),
		),
	)
})

var _ = Describe("StorageMigration target DV annotations and labels", func() {
	var (
		t *Task
	)
	ctx := context.Background()

	BeforeEach(func() {
		t = &Task{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			Log:    logf.Log.WithName("test"),
			Owner: &migrations.VirtualMachineStorageMigration{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-migration",
					Namespace: testNamespace,
					UID:       types.UID("test-uid"),
				},
			},
			Plan: &migrations.VirtualMachineStorageMigrationPlan{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-plan",
					Namespace: testNamespace,
				},
			},
		}
	})

	AfterEach(func() {
		CleanupResources(ctx, k8sClient)
	})

	It("should remove problematic annotations and labels from the target DV", func() {
		dvSpec := &cdiv1.DataVolumeSpec{
			Source: &cdiv1.DataVolumeSource{Snapshot: &cdiv1.DataVolumeSourceSnapshot{}},
			Storage: &cdiv1.StorageSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("5Gi"),
					},
				},
			},
		}
		vm := createVirtualMachineWithDVTemplate(dvSpec)
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		sourceDV := &cdiv1.DataVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testSourceDV,
				Namespace: testNamespace,
			},
			Spec: *dvSpec,
		}
		Expect(k8sClient.Create(ctx, sourceDV)).To(Succeed())

		sourcePVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testSourceDV,
				Namespace: testNamespace,
				Labels: map[string]string{
					"plan-name":      "my-forklift-plan",
					"plan-namespace": "forklift-ns",
					"keep-me":        "yes",
				},
				Annotations: map[string]string{
					"pv.kubernetes.io/bind-completed":               "true",
					"volume.beta.kubernetes.io/storage-provisioner": "provisioner-name",
					"pv.kubernetes.io/bound-by-controller":          "true",
					"volume.kubernetes.io/storage-provisioner":      "provisioner-name",
					"cdi.kubevirt.io/pruned-annotation":             "true",
					"k8s.io/CloneRequest":                           "default/source",
					"k8s.io/CloneOf":                                "true",
				},
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: "cdi.kubevirt.io/v1beta1",
						Kind:       "DataVolume",
						Name:       testSourceDV,
						UID:        sourceDV.UID,
					},
				},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				VolumeMode:  ptr.To(corev1.PersistentVolumeFilesystem),
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, sourcePVC)).To(Succeed())

		planVM := migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{
			VirtualMachineStorageMigrationPlanVirtualMachine: migrations.VirtualMachineStorageMigrationPlanVirtualMachine{
				Name: testVM,
				TargetMigrationPVCs: []migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC{
					{
						VolumeName: testVolume,
						DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{
							Name:             ptr.To(testTargetDV),
							StorageClassName: ptr.To(testStorageClass),
						},
					},
				},
			},
			SourcePVCs: []migrations.VirtualMachineStorageMigrationPlanSourcePVC{
				{
					VolumeName: testVolume,
					Name:       testSourceDV,
					Namespace:  testNamespace,
					SourcePVC:  *sourcePVC,
				},
			},
		}
		Expect(t.liveMigrateVM(ctx, planVM)).To(Succeed())

		targetDV := &cdiv1.DataVolume{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: testTargetDV}, targetDV)).To(Succeed())
		Expect(targetDV.Annotations).ToNot(HaveKey("pv.kubernetes.io/bind-completed"))
		Expect(targetDV.Annotations).ToNot(HaveKey("volume.beta.kubernetes.io/storage-provisioner"))
		Expect(targetDV.Annotations).ToNot(HaveKey("pv.kubernetes.io/bound-by-controller"))
		Expect(targetDV.Annotations).ToNot(HaveKey("volume.kubernetes.io/storage-provisioner"))
		Expect(targetDV.Annotations).ToNot(HaveKey("cdi.kubevirt.io/pruned-annotation"))
		Expect(targetDV.Annotations).ToNot(HaveKey("k8s.io/CloneRequest"))
		Expect(targetDV.Annotations).ToNot(HaveKey("k8s.io/CloneOf"))
		Expect(targetDV.Labels).ToNot(HaveKey("plan-name"))
		Expect(targetDV.Labels).ToNot(HaveKey("plan-namespace"))
		Expect(targetDV.Labels).To(HaveKeyWithValue("keep-me", "yes"))
	})
})

var _ = Describe("StorageMigration VM patch ordering", func() {
	ctx := context.Background()

	AfterEach(func() {
		CleanupResources(ctx, k8sClient)
	})

	It("should enrich DVTemplate with clone source for offline migration instead of creating a separate DV", func() {
		// When a volume has a DVTemplate, offline migration enriches the template with
		// a PVC clone source and lets KubeVirt create the DV, avoiding a race between
		// our controller and KubeVirt's VM controller.

		// Create source PVC
		sourcePVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testSourceDV,
				Namespace: testNamespace,
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, sourcePVC)).To(Succeed())

		// Create VM pointing to source PVC via DataVolume template
		vm := createVirtualMachineWithDVTemplate(&cdiv1.DataVolumeSpec{
			Storage: &cdiv1.StorageSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
				},
			},
		})
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())

		// Create operation tracker to record the order of operations
		tracker := &OperationTracker{Client: k8sClient}

		// Create task and plan with the tracker
		t := &Task{
			Client: tracker,
			Scheme: k8sClient.Scheme(),
			Log:    logf.Log.WithName("test"),
			Owner: &migrations.VirtualMachineStorageMigration{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-migration",
					Namespace: testNamespace,
					UID:       "test-migration-uid",
				},
			},
			Plan: &migrations.VirtualMachineStorageMigrationPlan{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-plan",
					Namespace: testNamespace,
					UID:       "test-plan-uid",
				},
			},
		}

		planVM := migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{
			VirtualMachineStorageMigrationPlanVirtualMachine: migrations.VirtualMachineStorageMigrationPlanVirtualMachine{
				Name: testVM,
				TargetMigrationPVCs: []migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC{
					{
						VolumeName: testVolume,
						DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{
							Name:             ptr.To(testTargetDV),
							StorageClassName: ptr.To(testStorageClass),
						},
					},
				},
			},
			SourcePVCs: []migrations.VirtualMachineStorageMigrationPlanSourcePVC{
				{
					VolumeName: testVolume,
					Name:       testSourceDV,
					Namespace:  testNamespace,
					SourcePVC:  *sourcePVC,
				},
			},
		}

		// Perform offline migration
		Expect(t.offlineMigrateVM(ctx, planVM)).To(Succeed())

		// Only a VM Patch — no DV Create (KubeVirt creates it from the enriched template)
		Expect(tracker.Operations).To(HaveLen(1), "Expected exactly 1 operation: Patch VM (no DV Create for DVTemplate volumes)")
		Expect(tracker.Operations[0]).To(ContainSubstring("Patch:*v1.VirtualMachine:"+testVM),
			"The only operation should be patching the VirtualMachine")

		// Verify VM was patched to point to new DV
		updatedVM := &virtv1.VirtualMachine{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: testVM}, updatedVM)).To(Succeed())

		// Check that VM now points to target DV in the DataVolumeTemplate
		Expect(updatedVM.Spec.DataVolumeTemplates).To(HaveLen(1))
		dvt := updatedVM.Spec.DataVolumeTemplates[0]
		Expect(dvt.Name).To(Equal(testTargetDV))

		// DVTemplate should have a PVC clone source pointing at the original source
		Expect(dvt.Spec.Source).ToNot(BeNil())
		Expect(dvt.Spec.Source.PVC).ToNot(BeNil())
		Expect(dvt.Spec.Source.PVC.Name).To(Equal(testSourceDV))
		Expect(dvt.Spec.Source.PVC.Namespace).To(Equal(testNamespace))
		Expect(dvt.Spec.SourceRef).To(BeNil())

		// DVTemplate should have the allowClaimAdoption annotation
		Expect(dvt.Annotations).To(HaveKeyWithValue("cdi.kubevirt.io/allowClaimAdoption", "true"))

		// DVTemplate should have migration labels
		Expect(dvt.Labels).To(HaveKeyWithValue(migrations.VirtualMachineStorageMigrationUIDLabel, "test-migration-uid"))
		Expect(dvt.Labels).To(HaveKeyWithValue(migrations.VirtualMachineStorageMigrationPlanUIDLabel, "test-plan-uid"))

		// Check that VM volumes reference the target DV
		Expect(updatedVM.Spec.Template.Spec.Volumes).To(HaveLen(1))
		Expect(updatedVM.Spec.Template.Spec.Volumes[0].Name).To(Equal(testVolume))
		Expect(updatedVM.Spec.Template.Spec.Volumes[0].VolumeSource.DataVolume).ToNot(BeNil())
		Expect(updatedVM.Spec.Template.Spec.Volumes[0].VolumeSource.DataVolume.Name).To(Equal(testTargetDV))

		// Verify no DV was created by our controller (KubeVirt will create it)
		targetDV := &cdiv1.DataVolume{}
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: testTargetDV}, targetDV)
		Expect(err).To(HaveOccurred())
		Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "DV should not be created by the controller for DVTemplate volumes")

		// Verify UpdateVolumesStrategy is NOT set for offline migration
		Expect(updatedVM.Spec.UpdateVolumesStrategy).To(BeNil(), "UpdateVolumesStrategy should not be set for offline migration")
	})

	It("should patch VM to point to new datavolume before creating the datavolume for offline migration", func() {
		// This test uses an OperationTracker to verify that operations happen in the correct order:
		// 1. VM is patched to reference the new DataVolume
		// 2. DataVolume is created
		//
		// IMPORTANT: This ordering ensures that if someone tries to start the VM during the
		// migration window, it will reference the new (not-yet-existing) DV and fail to start,
		// rather than starting with the old PVCs (which would be data-unsafe).

		// Create source PVC owned by the VM
		sourcePVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testSourceDV,
				Namespace: testNamespace,
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: virtv1.GroupVersion.String(),
						Kind:       virtv1.VirtualMachineGroupVersionKind.Kind,
						Name:       testVM,
						UID:        types.UID("test-vm-uid"),
					},
				},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, sourcePVC)).To(Succeed())

		// Create VM with a DataVolume volume source but no DVTemplate
		vm := &virtv1.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testVM,
				Namespace: testNamespace,
			},
			Spec: virtv1.VirtualMachineSpec{
				Template: &virtv1.VirtualMachineInstanceTemplateSpec{
					Spec: virtv1.VirtualMachineInstanceSpec{
						Volumes: []virtv1.Volume{
							{
								Name: testVolume,
								VolumeSource: virtv1.VolumeSource{
									DataVolume: &virtv1.DataVolumeSource{
										Name: testSourceDV,
									},
								},
							},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())

		// Create operation tracker to record the order of operations
		tracker := &OperationTracker{Client: k8sClient}

		// Create task and plan with the tracker
		t := &Task{
			Client: tracker,
			Scheme: k8sClient.Scheme(),
			Log:    logf.Log.WithName("test"),
			Owner: &migrations.VirtualMachineStorageMigration{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-migration",
					Namespace: testNamespace,
					UID:       "test-migration-uid",
				},
			},
			Plan: &migrations.VirtualMachineStorageMigrationPlan{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-plan",
					Namespace: testNamespace,
					UID:       "test-plan-uid",
				},
			},
		}

		planVM := migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{
			VirtualMachineStorageMigrationPlanVirtualMachine: migrations.VirtualMachineStorageMigrationPlanVirtualMachine{
				Name: testVM,
				TargetMigrationPVCs: []migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC{
					{
						VolumeName: testVolume,
						DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{
							Name:             ptr.To(testTargetDV),
							StorageClassName: ptr.To(testStorageClass),
						},
					},
				},
			},
			SourcePVCs: []migrations.VirtualMachineStorageMigrationPlanSourcePVC{
				{
					VolumeName: testVolume,
					Name:       testSourceDV,
					Namespace:  testNamespace,
					SourcePVC:  *sourcePVC,
				},
			},
		}

		// Perform offline migration
		Expect(t.offlineMigrateVM(ctx, planVM)).To(Succeed())

		// CRITICAL: Verify the order of operations
		// VM Patch must come before DataVolume Create
		Expect(tracker.Operations).To(HaveLen(2), "Expected exactly 2 operations: Patch VM and Create DV")
		Expect(tracker.Operations[0]).To(ContainSubstring("Patch:*v1.VirtualMachine:"+testVM),
			"First operation should be patching the VirtualMachine")
		Expect(tracker.Operations[1]).To(ContainSubstring("Create:*v1beta1.DataVolume:"+testTargetDV),
			"Second operation should be creating the DataVolume")

		// Verify VM was patched to point to new DV
		updatedVM := &virtv1.VirtualMachine{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: testVM}, updatedVM)).To(Succeed())

		// Check that VM volumes reference the target DV
		Expect(updatedVM.Spec.Template.Spec.Volumes).To(HaveLen(1))
		Expect(updatedVM.Spec.Template.Spec.Volumes[0].Name).To(Equal(testVolume))
		Expect(updatedVM.Spec.Template.Spec.Volumes[0].VolumeSource.DataVolume).ToNot(BeNil())
		Expect(updatedVM.Spec.Template.Spec.Volumes[0].VolumeSource.DataVolume.Name).To(Equal(testTargetDV))

		// Verify target DV was created
		targetDV := &cdiv1.DataVolume{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: testTargetDV}, targetDV)).To(Succeed())

		// The target DV must be owned by the VM otherwise external cleanup may delete the ownerless DV/PVC causing data loss.
		Expect(targetDV.OwnerReferences).To(ContainElement(SatisfyAll(
			HaveField("Kind", virtv1.VirtualMachineGroupVersionKind.Kind),
			HaveField("Name", testVM),
			HaveField("UID", vm.UID),
		)))

		// CRITICAL: Verify UpdateVolumesStrategy is NOT set for offline migration
		// This prevents the VM from starting until DVs are in Succeeded/WaitForFirstConsumer phase
		Expect(updatedVM.Spec.UpdateVolumesStrategy).To(BeNil(), "UpdateVolumesStrategy should not be set for offline migration to prevent VM from starting prematurely")
	})

	It("should enrich DVTemplate volume and create DV for non-DVTemplate volume in the same VM", func() {
		const (
			dvtVolume     = "dvt-disk"
			dvtSourceName = "dvt-source"
			dvtTargetName = "dvt-target"
			pvcVolume     = "pvc-disk"
			pvcSourceName = "pvc-source"
			pvcTargetName = "pvc-target"
		)

		dvtSourcePVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      dvtSourceName,
				Namespace: testNamespace,
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("10Gi"),
					},
				},
			},
		}
		pvcSourcePVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      pvcSourceName,
				Namespace: testNamespace,
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("5Gi"),
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, dvtSourcePVC)).To(Succeed())
		Expect(k8sClient.Create(ctx, pvcSourcePVC)).To(Succeed())

		vm := &virtv1.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testVM,
				Namespace: testNamespace,
			},
			Spec: virtv1.VirtualMachineSpec{
				DataVolumeTemplates: []virtv1.DataVolumeTemplateSpec{
					{
						ObjectMeta: metav1.ObjectMeta{Name: dvtSourceName},
						Spec: cdiv1.DataVolumeSpec{
							Source: &cdiv1.DataVolumeSource{
								Blank: &cdiv1.DataVolumeBlankImage{},
							},
							Storage: &cdiv1.StorageSpec{
								Resources: corev1.VolumeResourceRequirements{
									Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
								},
							},
						},
					},
				},
				Template: &virtv1.VirtualMachineInstanceTemplateSpec{
					Spec: virtv1.VirtualMachineInstanceSpec{
						Volumes: []virtv1.Volume{
							{
								Name: dvtVolume,
								VolumeSource: virtv1.VolumeSource{
									DataVolume: &virtv1.DataVolumeSource{Name: dvtSourceName},
								},
							},
							{
								Name: pvcVolume,
								VolumeSource: virtv1.VolumeSource{
									DataVolume: &virtv1.DataVolumeSource{Name: pvcSourceName},
								},
							},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())

		tracker := &OperationTracker{Client: k8sClient}
		t := &Task{
			Client: tracker,
			Scheme: k8sClient.Scheme(),
			Log:    logf.Log.WithName("test"),
			Owner: &migrations.VirtualMachineStorageMigration{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-migration",
					Namespace: testNamespace,
					UID:       "test-migration-uid",
				},
			},
			Plan: &migrations.VirtualMachineStorageMigrationPlan{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-plan",
					Namespace: testNamespace,
					UID:       "test-plan-uid",
				},
			},
		}

		planVM := migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{
			VirtualMachineStorageMigrationPlanVirtualMachine: migrations.VirtualMachineStorageMigrationPlanVirtualMachine{
				Name: testVM,
				TargetMigrationPVCs: []migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC{
					{
						VolumeName: dvtVolume,
						DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{
							Name:             ptr.To(dvtTargetName),
							StorageClassName: ptr.To(testStorageClass),
						},
					},
					{
						VolumeName: pvcVolume,
						DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{
							Name:             ptr.To(pvcTargetName),
							StorageClassName: ptr.To(testStorageClass),
						},
					},
				},
			},
			SourcePVCs: []migrations.VirtualMachineStorageMigrationPlanSourcePVC{
				{
					VolumeName: dvtVolume,
					Name:       dvtSourceName,
					Namespace:  testNamespace,
					SourcePVC:  *dvtSourcePVC,
				},
				{
					VolumeName: pvcVolume,
					Name:       pvcSourceName,
					Namespace:  testNamespace,
					SourcePVC:  *pvcSourcePVC,
				},
			},
		}

		Expect(t.offlineMigrateVM(ctx, planVM)).To(Succeed())

		// Patch VM + Create DV only for the non-DVTemplate volume
		Expect(tracker.Operations).To(HaveLen(2), "Expected Patch VM and Create DV (only for non-DVTemplate volume)")
		Expect(tracker.Operations[0]).To(ContainSubstring("Patch:*v1.VirtualMachine:" + testVM))
		Expect(tracker.Operations[1]).To(ContainSubstring("Create:*v1beta1.DataVolume:" + pvcTargetName))

		updatedVM := &virtv1.VirtualMachine{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: testVM}, updatedVM)).To(Succeed())

		// DVTemplate volume should be enriched with clone source
		Expect(updatedVM.Spec.DataVolumeTemplates).To(HaveLen(1))
		dvt := updatedVM.Spec.DataVolumeTemplates[0]
		Expect(dvt.Name).To(Equal(dvtTargetName))
		Expect(dvt.Spec.Source).ToNot(BeNil())
		Expect(dvt.Spec.Source.PVC).ToNot(BeNil())
		Expect(dvt.Spec.Source.PVC.Name).To(Equal(dvtSourceName))
		Expect(dvt.Annotations).To(HaveKeyWithValue("cdi.kubevirt.io/allowClaimAdoption", "true"))
		Expect(dvt.Labels).To(HaveKeyWithValue(migrations.VirtualMachineStorageMigrationUIDLabel, "test-migration-uid"))

		// No DV should be created for the DVTemplate volume
		dvtDV := &cdiv1.DataVolume{}
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: dvtTargetName}, dvtDV)
		Expect(err).To(HaveOccurred())
		Expect(k8serrors.IsNotFound(err)).To(BeTrue())

		// DV should be created for the non-DVTemplate volume
		pvcDV := &cdiv1.DataVolume{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: pvcTargetName}, pvcDV)).To(Succeed())
		Expect(pvcDV.Spec.Source.PVC).ToNot(BeNil())
		Expect(pvcDV.Spec.Source.PVC.Name).To(Equal(pvcSourceName))
	})

	Context("Multiple volumes with multiple VMs", func() {
		const (
			vm1Name       = "test-vm-1"
			vm2Name       = "test-vm-2"
			rootVolume    = "rootdisk"
			dataVolume    = "datadisk"
			vm1RootSrc    = "vm1-root-src"
			vm1DataSrc    = "vm1-data-src"
			vm1RootTarget = "vm1-root-target"
			vm1DataTarget = "vm1-data-target"
			vm2RootSrc    = "vm2-root-src"
			vm2DataSrc    = "vm2-data-src"
			vm2RootTarget = "vm2-root-target"
			vm2DataTarget = "vm2-data-target"
		)

		createVMWithTwoVolumes := func(vmName, rootDV, dataDV string) *virtv1.VirtualMachine {
			return &virtv1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      vmName,
					Namespace: testNamespace,
				},
				Spec: virtv1.VirtualMachineSpec{
					DataVolumeTemplates: []virtv1.DataVolumeTemplateSpec{
						{
							ObjectMeta: metav1.ObjectMeta{
								Name: rootDV,
							},
							Spec: cdiv1.DataVolumeSpec{
								Source: &cdiv1.DataVolumeSource{
									Blank: &cdiv1.DataVolumeBlankImage{},
								},
								Storage: &cdiv1.StorageSpec{
									Resources: corev1.VolumeResourceRequirements{
										Requests: corev1.ResourceList{
											corev1.ResourceStorage: resource.MustParse("10Gi"),
										},
									},
									StorageClassName: ptr.To(testStorageClass),
								},
							},
						},
						{
							ObjectMeta: metav1.ObjectMeta{
								Name: dataDV,
							},
							Spec: cdiv1.DataVolumeSpec{
								Source: &cdiv1.DataVolumeSource{
									Blank: &cdiv1.DataVolumeBlankImage{},
								},
								Storage: &cdiv1.StorageSpec{
									Resources: corev1.VolumeResourceRequirements{
										Requests: corev1.ResourceList{
											corev1.ResourceStorage: resource.MustParse("20Gi"),
										},
									},
									StorageClassName: ptr.To(testStorageClass),
								},
							},
						},
					},
					Template: &virtv1.VirtualMachineInstanceTemplateSpec{
						Spec: virtv1.VirtualMachineInstanceSpec{
							Volumes: []virtv1.Volume{
								{
									Name: rootVolume,
									VolumeSource: virtv1.VolumeSource{
										DataVolume: &virtv1.DataVolumeSource{
											Name: rootDV,
										},
									},
								},
								{
									Name: dataVolume,
									VolumeSource: virtv1.VolumeSource{
										DataVolume: &virtv1.DataVolumeSource{
											Name: dataDV,
										},
									},
								},
							},
						},
					},
				},
			}
		}

		createPlanVMWithTwoVolumes := func(rootSrc, dataSrc, rootTarget, dataTarget string) migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine {
			return migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{
				VirtualMachineStorageMigrationPlanVirtualMachine: migrations.VirtualMachineStorageMigrationPlanVirtualMachine{
					TargetMigrationPVCs: []migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC{
						{
							VolumeName: rootVolume,
							DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{
								Name:             ptr.To(rootTarget),
								StorageClassName: ptr.To("new-storage-class"),
							},
						},
						{
							VolumeName: dataVolume,
							DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{
								Name:             ptr.To(dataTarget),
								StorageClassName: ptr.To("new-storage-class"),
							},
						},
					},
				},
				SourcePVCs: []migrations.VirtualMachineStorageMigrationPlanSourcePVC{
					{
						VolumeName: rootVolume,
						Name:       rootSrc,
						Namespace:  testNamespace,
					},
					{
						VolumeName: dataVolume,
						Name:       dataSrc,
						Namespace:  testNamespace,
					},
				},
			}
		}

		It("should correctly map multiple volumes for live migration without swapping source and target", func() {
			// Create first VM with two volumes
			vm1 := createVMWithTwoVolumes(vm1Name, vm1RootSrc, vm1DataSrc)
			Expect(k8sClient.Create(ctx, vm1)).To(Succeed())

			// Create second VM with two volumes
			vm2 := createVMWithTwoVolumes(vm2Name, vm2RootSrc, vm2DataSrc)
			Expect(k8sClient.Create(ctx, vm2)).To(Succeed())

			// Create plan for VM1
			planVM1 := createPlanVMWithTwoVolumes(vm1RootSrc, vm1DataSrc, vm1RootTarget, vm1DataTarget)

			// Create plan for VM2
			planVM2 := createPlanVMWithTwoVolumes(vm2RootSrc, vm2DataSrc, vm2RootTarget, vm2DataTarget)

			// Update VM1 for live migration
			t := &Task{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Log:    logf.Log.WithName("test"),
			}
			Expect(t.updateVMForStorageMigration(ctx, vm1, planVM1)).To(Succeed())

			// Update VM2 for live migration
			Expect(t.updateVMForStorageMigration(ctx, vm2, planVM2)).To(Succeed())

			// Verify VM1 updates
			updatedVM1 := &virtv1.VirtualMachine{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: vm1Name}, updatedVM1)).To(Succeed())

			// CRITICAL: Verify VM1 source and target are NOT swapped
			Expect(updatedVM1.Spec.Template.Spec.Volumes).To(HaveLen(2))

			// Root volume should point to TARGET (not source!)
			rootVol := findVolume(updatedVM1.Spec.Template.Spec.Volumes, rootVolume)
			Expect(rootVol).ToNot(BeNil(), "rootdisk volume should exist")
			Expect(rootVol.DataVolume).ToNot(BeNil(), "rootdisk should have DataVolume source")
			Expect(rootVol.DataVolume.Name).To(Equal(vm1RootTarget), "rootdisk should point to TARGET not source")

			// Data volume should point to TARGET (not source!)
			dataVol := findVolume(updatedVM1.Spec.Template.Spec.Volumes, dataVolume)
			Expect(dataVol).ToNot(BeNil(), "datadisk volume should exist")
			Expect(dataVol.DataVolume).ToNot(BeNil(), "datadisk should have DataVolume source")
			Expect(dataVol.DataVolume.Name).To(Equal(vm1DataTarget), "datadisk should point to TARGET not source")

			// Verify DataVolumeTemplates are updated correctly
			Expect(updatedVM1.Spec.DataVolumeTemplates).To(HaveLen(2))
			rootDVT := findDataVolumeTemplate(updatedVM1.Spec.DataVolumeTemplates, vm1RootTarget)
			Expect(rootDVT).ToNot(BeNil(), "root DataVolumeTemplate should exist with target name")
			Expect(*rootDVT.Spec.Storage.StorageClassName).To(Equal("new-storage-class"))

			dataDVT := findDataVolumeTemplate(updatedVM1.Spec.DataVolumeTemplates, vm1DataTarget)
			Expect(dataDVT).ToNot(BeNil(), "data DataVolumeTemplate should exist with target name")
			Expect(*dataDVT.Spec.Storage.StorageClassName).To(Equal("new-storage-class"))

			// Verify UpdateVolumesStrategy is set for live migration
			Expect(updatedVM1.Spec.UpdateVolumesStrategy).ToNot(BeNil())
			Expect(*updatedVM1.Spec.UpdateVolumesStrategy).To(Equal(virtv1.UpdateVolumesStrategyMigration))

			// Verify VM2 updates
			updatedVM2 := &virtv1.VirtualMachine{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: vm2Name}, updatedVM2)).To(Succeed())

			// CRITICAL: Verify VM2 source and target are also NOT swapped
			Expect(updatedVM2.Spec.Template.Spec.Volumes).To(HaveLen(2))

			rootVol2 := findVolume(updatedVM2.Spec.Template.Spec.Volumes, rootVolume)
			Expect(rootVol2.DataVolume.Name).To(Equal(vm2RootTarget), "VM2 rootdisk should point to TARGET not source")

			dataVol2 := findVolume(updatedVM2.Spec.Template.Spec.Volumes, dataVolume)
			Expect(dataVol2.DataVolume.Name).To(Equal(vm2DataTarget), "VM2 datadisk should point to TARGET not source")
		})

		It("should correctly map multiple volumes for offline migration without swapping source and target", func() {
			// Create VM with two volumes
			vm := createVMWithTwoVolumes(vm1Name, vm1RootSrc, vm1DataSrc)
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())

			// Create plan
			planVM := createPlanVMWithTwoVolumes(vm1RootSrc, vm1DataSrc, vm1RootTarget, vm1DataTarget)

			// Update VM for offline migration
			t := &Task{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Log:    logf.Log.WithName("test"),
			}
			Expect(t.updateVMForOfflineStorageMigration(ctx, vm, planVM, map[string]string{})).To(Succeed())

			// Verify VM updates
			updatedVM := &virtv1.VirtualMachine{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: vm1Name}, updatedVM)).To(Succeed())

			// CRITICAL: Verify source and target are NOT swapped
			rootVol := findVolume(updatedVM.Spec.Template.Spec.Volumes, rootVolume)
			Expect(rootVol.DataVolume.Name).To(Equal(vm1RootTarget), "rootdisk should point to TARGET not source")

			dataVol := findVolume(updatedVM.Spec.Template.Spec.Volumes, dataVolume)
			Expect(dataVol.DataVolume.Name).To(Equal(vm1DataTarget), "datadisk should point to TARGET not source")

			// Verify UpdateVolumesStrategy is NOT set for offline migration
			Expect(updatedVM.Spec.UpdateVolumesStrategy).To(BeNil())
		})

		It("should handle volume order correctly when source order differs from spec order", func() {
			// Create VM with volumes in one order (rootdisk, datadisk)
			vm := createVMWithTwoVolumes(vm1Name, vm1RootSrc, vm1DataSrc)
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())

			// Create plan with volumes in DIFFERENT order (datadisk first, rootdisk second)
			planVM := migrations.VirtualMachineStorageMigrationPlanStatusVirtualMachine{
				VirtualMachineStorageMigrationPlanVirtualMachine: migrations.VirtualMachineStorageMigrationPlanVirtualMachine{
					TargetMigrationPVCs: []migrations.VirtualMachineStorageMigrationPlanTargetMigrationPVC{
						{
							VolumeName: dataVolume,
							DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{
								Name:             ptr.To(vm1DataTarget),
								StorageClassName: ptr.To("new-storage-class"),
							},
						},
						{
							VolumeName: rootVolume,
							DestinationPVC: migrations.VirtualMachineStorageMigrationPlanDestinationPVC{
								Name:             ptr.To(vm1RootTarget),
								StorageClassName: ptr.To("new-storage-class"),
							},
						},
					},
				},
				SourcePVCs: []migrations.VirtualMachineStorageMigrationPlanSourcePVC{
					{
						VolumeName: dataVolume, // Note: data volume FIRST
						Name:       vm1DataSrc,
						Namespace:  testNamespace,
					},
					{
						VolumeName: rootVolume, // Note: root volume SECOND
						Name:       vm1RootSrc,
						Namespace:  testNamespace,
					},
				},
			}

			// Update VM
			t := &Task{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Log:    logf.Log.WithName("test"),
			}
			Expect(t.updateVMForStorageMigration(ctx, vm, planVM)).To(Succeed())

			// Verify volumes are mapped correctly by volumeName, not by index
			updatedVM := &virtv1.VirtualMachine{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: testNamespace, Name: vm1Name}, updatedVM)).To(Succeed())

			// CRITICAL: Mapping should be by volumeName, so order doesn't matter
			rootVol := findVolume(updatedVM.Spec.Template.Spec.Volumes, rootVolume)
			Expect(rootVol.DataVolume.Name).To(Equal(vm1RootTarget), "rootdisk should map to correct target regardless of plan order")

			dataVol := findVolume(updatedVM.Spec.Template.Spec.Volumes, dataVolume)
			Expect(dataVol.DataVolume.Name).To(Equal(vm1DataTarget), "datadisk should map to correct target regardless of plan order")
		})
	})
})

// Helper functions for multi-volume tests
func findVolume(volumes []virtv1.Volume, name string) *virtv1.Volume {
	for i := range volumes {
		if volumes[i].Name == name {
			return &volumes[i]
		}
	}
	return nil
}

func findDataVolumeTemplate(templates []virtv1.DataVolumeTemplateSpec, name string) *virtv1.DataVolumeTemplateSpec {
	for i := range templates {
		if templates[i].Name == name {
			return &templates[i]
		}
	}
	return nil
}
