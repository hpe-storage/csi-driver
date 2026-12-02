// Copyright 2019 Hewlett Packard Enterprise Development LP

package kubernetes

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	rbac_v1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

var (
	flavor *Flavor
)

func TestMain(m *testing.M) {
	clientSet, err := NewCluster(3)
	if err != nil {
		os.Exit(1)
	}
	flavor = &Flavor{kubeClient: clientSet}
	code := m.Run()
	os.Exit(code)
}

// New creates a fake K8s cluster
func NewCluster(nodes int) (*fake.Clientset, error) {
	clientset := fake.NewSimpleClientset()
	for i := 0; i < nodes; i++ {
		ready := v1.NodeCondition{Type: v1.NodeReady, Status: v1.ConditionTrue}
		name := fmt.Sprintf("node%d", i)
		n := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   name,
				Labels: map[string]string{nfsNodeSelectorKey: nfsNodeSelectorDefaultValue},
			},
			Status: v1.NodeStatus{
				Conditions: []v1.NodeCondition{
					ready,
				},
				Addresses: []v1.NodeAddress{
					{
						Type:    v1.NodeExternalIP,
						Address: fmt.Sprintf("%d.%d.%d.%d", i, i, i, i),
					},
				},
			},
		}
		_, err := clientset.CoreV1().Nodes().Create(context.Background(), n, metav1.CreateOptions{})
		if err != nil {
			return nil, err
		}

	}
	return clientset, nil
}

func TestGetNodes(t *testing.T) {
	nodes, err := flavor.getNFSNodes(nfsNodeSelectorDefaultValue)
	assert.Nil(t, err)
	assert.NotNil(t, nodes)
	assert.Equal(t, len(nodes), 3)
}

func TestCreateNFSNamespace(t *testing.T) {
	namespace, err := flavor.createNFSNamespace(defaultNFSNamespace)
	assert.Nil(t, err)
	assert.Equal(t, namespace.ObjectMeta.Name, defaultNFSNamespace)
}

func TestCreateNFSService(t *testing.T) {
	err := flavor.createNFSService("hpe-nfs-my-service", defaultNFSNamespace)
	assert.Nil(t, err)
	service, err := flavor.getNFSService("hpe-nfs-my-service", defaultNFSNamespace)
	assert.Nil(t, err)
	assert.NotNil(t, service)
	assert.Equal(t, service.ObjectMeta.Name, "hpe-nfs-my-service")
	assert.Equal(t, v1.ServiceTypeClusterIP, service.Spec.Type)
}

func TestCreateServiceAccount(t *testing.T) {
	err := flavor.createServiceAccount(defaultNFSNamespace)
	assert.Nil(t, err)
	serviceAccount, err := flavor.kubeClient.CoreV1().ServiceAccounts(defaultNFSNamespace).Get(context.Background(), nfsServiceAccount, metav1.GetOptions{})
	assert.Nil(t, err)
	assert.Equal(t, serviceAccount.ObjectMeta.Name, nfsServiceAccount)
	// run duplicate call and make sure we don't throw an error if service account already exists
	err = flavor.createServiceAccount(defaultNFSNamespace)
	assert.Nil(t, err)
}

func TestCreateConfigMap(t *testing.T) {
	err := flavor.createNFSConfigMap(defaultNFSNamespace, "testdomain.com")
	assert.Nil(t, err)
	configMap, err := flavor.kubeClient.CoreV1().ConfigMaps(defaultNFSNamespace).Get(context.Background(), nfsConfigMap, metav1.GetOptions{})
	assert.Nil(t, err)
	assert.Equal(t, configMap.ObjectMeta.Name, nfsConfigMap)
	ganeshaConfig, ok := configMap.Data[nfsConfigFile]
	assert.True(t, ok)
	assert.NotEmpty(t, ganeshaConfig)

	// Validate domain substitution
	assert.Contains(t, ganeshaConfig, `DomainName = "testdomain.com";`)
	assert.NotContains(t, ganeshaConfig, "REPLACE_DOMAIN")

	// Validate NFS_Core_Param section
	assert.Contains(t, ganeshaConfig, "NFS_Protocols= 4;")
	assert.Contains(t, ganeshaConfig, "NFS_Port = 2049;")
	assert.Contains(t, ganeshaConfig, "fsid_device = false;")

	// Validate NFSv4 section
	assert.Contains(t, ganeshaConfig, "Graceless = true;")
	assert.Contains(t, ganeshaConfig, "UseGetpwnam = true;")

	// Validate key NFS and MDCACHE defaults
	assert.Contains(t, ganeshaConfig, "MDCACHE")
	assert.Contains(t, ganeshaConfig, "Dir_Chunk = 0;")
	assert.Contains(t, ganeshaConfig, "Entries_HWMark = 50000;")
	assert.Contains(t, ganeshaConfig, "LRU_Run_Interval = 90;")
	assert.Contains(t, ganeshaConfig, "Use_Getattr_Directory_Invalidation = true;")

	// Validate EXPORT section
	assert.Contains(t, ganeshaConfig, "Export_Id = 716;")
	assert.Contains(t, ganeshaConfig, "Path = /export;")
	assert.Contains(t, ganeshaConfig, "Pseudo = /export;")
	assert.Contains(t, ganeshaConfig, "Access_Type = RW;")
	assert.Contains(t, ganeshaConfig, "Squash = No_Root_Squash;")
	assert.Contains(t, ganeshaConfig, "Transports = TCP;")
	assert.Contains(t, ganeshaConfig, `SecType = "sys";`)
	assert.Contains(t, ganeshaConfig, "Attr_Expiration_Time = -1;")
	assert.Contains(t, ganeshaConfig, "Name = VFS;")
}

func TestGetNFSSpec(t *testing.T) {
	createParams := make(map[string]string)

	// test with defaults
	spec, err := flavor.getNFSSpec(createParams)
	assert.Nil(t, err)
	assert.NotNil(t, spec)
	assert.Equal(t, defaultNFSImage, spec.image)
	expectedDefaultCPU, _ := resource.ParseQuantity("1000m")
	expectedDefaultMemory, _ := resource.ParseQuantity("2Gi")
	assert.Equal(t, spec.resourceRequirements.Limits[v1.ResourceCPU], expectedDefaultCPU)
	assert.Equal(t, spec.resourceRequirements.Limits[v1.ResourceMemory], expectedDefaultMemory)
	//assert.Nil(t, spec.resourceRequirements)
	assert.Equal(t, 1, len(spec.nodeSelector))
	assert.Equal(t, "kubernetes.io/hostname", spec.topologyKey)

	// test with overrides
	createParams["nfsNamespace"] = "my-nfs-namespace"
	createParams["nfsProvisionerImage"] = "hpestorage/my-nfs-image:my-tag"
	createParams["nfsResourceLimitsCpuM"] = "500m"
	createParams["nfsResourceLimitsMemoryMi"] = "100Mi"

	spec, err = flavor.getNFSSpec(createParams)
	assert.Nil(t, err)
	assert.NotNil(t, spec)
	assert.Equal(t, spec.image, "hpestorage/my-nfs-image:my-tag")
	expectedCPU, _ := resource.ParseQuantity("500m")
	expectedMemory, _ := resource.ParseQuantity("100Mi")
	assert.Equal(t, spec.resourceRequirements.Limits[v1.ResourceCPU], expectedCPU)
	assert.Equal(t, spec.resourceRequirements.Limits[v1.ResourceMemory], expectedMemory)

	// test invalid cpu
	createParams["nfsResourceLimitsCpuM"] = "500x"
	spec, err = flavor.getNFSSpec(createParams)
	assert.NotNil(t, err)

	// test invalid memory
	createParams["nfsResourceLimitsCpuM"] = "500m"
	// Only suffixes: E, P, T, G, M, K and power-of-two equivalents: Ei, Pi, Ti, Gi, Mi, Ki are allowed
	createParams["nfsResourceLimitsMemoryMi"] = "100MB"
	spec, err = flavor.getNFSSpec(createParams)
	assert.NotNil(t, err)
	createParams["nfsResourceLimitsMemoryMi"] = "2Gi"
	//setting nfsTolerationSeconds with non integer to check error condition
	createParams["nfsTolerationSeconds"] = "100MB"
	spec, err = flavor.getNFSSpec(createParams)
	assert.NotNil(t, err)
	assert.True(t, strings.Contains(err.Error(), "strconv.Atoi: parsing \"100MB\""))
	createParams["nfsTolerationSeconds"] = "300"
	spec, err = flavor.getNFSSpec(createParams)
	assert.Nil(t, err)
	assert.NotNil(t, spec)
	// check the tolerationSeconds value
	var num int64 = 300
	assert.Equal(t, num, *spec.tolerationSeconds)
}

func TestMakeNFSDeployment(t *testing.T) {
	var nfsSpec NFSSpec
	nfsSpec.image = "hpestorage/my-nfs-image:my-tag"
	nfsSpec.volumeClaim = ""
	resourceLimits := make(v1.ResourceList)
	cpuQuantity, _ := resource.ParseQuantity(defaultRLimitCPU)
	resourceLimits[v1.ResourceCPU] = cpuQuantity
	memoryLimitsQuantity, _ := resource.ParseQuantity(defaultRLimitMemory)
	resourceLimits[v1.ResourceMemory] = memoryLimitsQuantity
	resourceRequests := make(v1.ResourceList)
	cpuRequestsQuantity, _ := resource.ParseQuantity(defaultRRequestCPU)
	memoryRequestsQuantity, _ := resource.ParseQuantity(defaultRRequestMemory)
	resourceRequests[v1.ResourceMemory] = memoryRequestsQuantity
	resourceRequests[v1.ResourceCPU] = cpuRequestsQuantity
	nfsSpec.resourceRequirements = &v1.ResourceRequirements{
		Limits:   resourceLimits,
		Requests: resourceRequests,
	}
	nfsSpec.labelKey = defaultPodLabelKey
	nfsSpec.labelValue = defaultPodLabelValue
	nfsSpec.sourceNamespace = defaultNFSNamespace
	nfsSpec.sourceVolumeClaim = nfsSpec.volumeClaim
	dep := flavor.makeNFSDeployment("hpe-nfs-b50dea26-e6d5-4ab4-868e-033256aa1acd-649f89c89b-48t4k", &nfsSpec, defaultNFSNamespace)
	var num int64 = 30
	assert.Equal(t, *dep.Spec.Template.Spec.Tolerations[0].TolerationSeconds, num)
	num = 300
	nfsSpec.tolerationSeconds = &num
	dep = flavor.makeNFSDeployment("hpe-nfs-b50dea26-e6d5-4ab4-868e-033256aa1acd-649f89c89b-48t4k", &nfsSpec, defaultNFSNamespace)
	assert.Equal(t, *dep.Spec.Template.Spec.Tolerations[0].TolerationSeconds, num)
}

func TestCreateNFSServiceDuplicate(t *testing.T) {
	serviceName := "hpe-nfs-duplicate-test"
	err := flavor.createNFSService(serviceName, defaultNFSNamespace)
	assert.Nil(t, err)
	// create duplicate and ensure no error is thrown
	err = flavor.createNFSService(serviceName, defaultNFSNamespace)
	assert.Nil(t, err)
}

func TestGetNFSServiceNotFound(t *testing.T) {
	service, err := flavor.getNFSService("non-existent-service", defaultNFSNamespace)
	assert.NotNil(t, err)
	assert.Nil(t, service)
}

func TestMakeNFSDeploymentValidation(t *testing.T) {
	var nfsSpec NFSSpec
	nfsSpec.image = "hpestorage/test-image:v1.0"
	nfsSpec.volumeClaim = "test-pvc"
	nfsSpec.labelKey = "test-label-key"
	nfsSpec.labelValue = "test-label-value"
	nfsSpec.sourceNamespace = "test-namespace"
	nfsSpec.sourceVolumeClaim = "source-pvc"

	dep := flavor.makeNFSDeployment("test-deployment", &nfsSpec, "test-ns")

	assert.NotNil(t, dep)
	assert.Equal(t, "test-deployment", dep.ObjectMeta.Name)
	assert.Equal(t, "test-ns", dep.ObjectMeta.Namespace)
	assert.Equal(t, "hpestorage/test-image:v1.0", dep.Spec.Template.Spec.Containers[0].Image)
}

func TestGetNFSSpecWithCustomNodeSelector(t *testing.T) {
	// Create a node with custom label value
	ready := v1.NodeCondition{Type: v1.NodeReady, Status: v1.ConditionTrue}
	customNode := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "custom-node",
			Labels: map[string]string{nfsNodeSelectorKey: "custom-value"},
		},
		Status: v1.NodeStatus{
			Conditions: []v1.NodeCondition{ready},
			Addresses: []v1.NodeAddress{
				{
					Type:    v1.NodeExternalIP,
					Address: "10.10.10.10",
				},
			},
		},
	}
	_, err := flavor.kubeClient.CoreV1().Nodes().Create(context.Background(), customNode, metav1.CreateOptions{})
	assert.Nil(t, err)

	createParams := make(map[string]string)
	createParams["nfsNodeSelector"] = "custom-value"

	spec, err := flavor.getNFSSpec(createParams)
	assert.Nil(t, err)
	assert.NotNil(t, spec)
	assert.Equal(t, 1, len(spec.nodeSelector))
	assert.Contains(t, spec.nodeSelector, nfsNodeSelectorKey)
	assert.Equal(t, "custom-value", spec.nodeSelector[nfsNodeSelectorKey])
}

func TestCreateConfigMapDuplicate(t *testing.T) {
	namespace := fmt.Sprintf("test-config-namespace-%d", time.Now().UnixNano())
	initialDomain := "example.com"
	updatedDomain := "updated.example.com"

	// create namespace first
	_, err := flavor.createNFSNamespace(namespace)
	assert.Nil(t, err)

	// initial create
	err = flavor.createNFSConfigMap(namespace, initialDomain)
	assert.Nil(t, err)

	// second call should update existing ConfigMap data
	err = flavor.createNFSConfigMap(namespace, updatedDomain)
	assert.Nil(t, err)

	configMap, err := flavor.kubeClient.CoreV1().ConfigMaps(namespace).Get(context.Background(), nfsConfigMap, metav1.GetOptions{})
	assert.Nil(t, err)
	assert.Equal(t, nfsConfigMap, configMap.ObjectMeta.Name)

	ganeshaConfig, ok := configMap.Data[nfsConfigFile]
	assert.True(t, ok)
	assert.Contains(t, ganeshaConfig, `DomainName = "updated.example.com";`)
	assert.NotContains(t, ganeshaConfig, `DomainName = "example.com";`)

	// ensure there is still only one ConfigMap object
	configMapList, err := flavor.kubeClient.CoreV1().ConfigMaps(namespace).List(context.Background(), metav1.ListOptions{})
	assert.Nil(t, err)
	assert.Equal(t, 1, len(configMapList.Items))

	// Validate no-op guard: same input should not issue another Update action
	fakeClient, ok := flavor.kubeClient.(*fake.Clientset)
	assert.True(t, ok)

	countConfigMapUpdates := func() int {
		count := 0
		for _, action := range fakeClient.Actions() {
			if action.GetVerb() == "update" && action.GetResource().Resource == "configmaps" {
				count++
			}
		}
		return count
	}

	updatesBeforeNoOpCall := countConfigMapUpdates()

	// third call with same desired state should hit no-op guard and skip Update
	err = flavor.createNFSConfigMap(namespace, updatedDomain)
	assert.Nil(t, err)

	updatesAfterNoOpCall := countConfigMapUpdates()
	assert.Equal(t, updatesBeforeNoOpCall, updatesAfterNoOpCall, "no-op path should not perform configmap update")
}

func TestGetNodesWithEmptySelector(t *testing.T) {
	nodes, err := flavor.getNFSNodes("")
	assert.Nil(t, err)
	// Empty selector value should match no nodes (all test nodes have value "true", not "")
	assert.Equal(t, 0, len(nodes))
}

func TestCreateNFSNamespaceDuplicate(t *testing.T) {
	namespace := "test-duplicate-namespace"

	// create namespace first time
	ns1, err := flavor.createNFSNamespace(namespace)
	assert.Nil(t, err)
	assert.Equal(t, namespace, ns1.ObjectMeta.Name)

	// create duplicate namespace - should return AlreadyExists error
	ns2, err := flavor.createNFSNamespace(namespace)
	assert.NotNil(t, err)
	assert.Nil(t, ns2)
	assert.Contains(t, err.Error(), "already exists")
}

func TestGetNFSSpecWithEmptyImage(t *testing.T) {
	createParams := make(map[string]string)
	createParams["nfsProvisionerImage"] = ""

	spec, err := flavor.getNFSSpec(createParams)
	assert.Nil(t, err)
	assert.NotNil(t, spec)
	// Empty string in params overrides the default, resulting in empty image
	assert.Equal(t, "", spec.image)
}

func TestMakeNFSDeploymentWithNilResourceRequirements(t *testing.T) {
	var nfsSpec NFSSpec
	nfsSpec.image = "hpestorage/test-nfs:latest"
	nfsSpec.volumeClaim = "test-vol"
	nfsSpec.labelKey = "app"
	nfsSpec.labelValue = "nfs-test"
	nfsSpec.sourceNamespace = defaultNFSNamespace
	nfsSpec.sourceVolumeClaim = "test-vol"
	nfsSpec.resourceRequirements = nil

	dep := flavor.makeNFSDeployment("test-nfs-deployment", &nfsSpec, defaultNFSNamespace)

	assert.NotNil(t, dep)
	assert.Equal(t, "test-nfs-deployment", dep.ObjectMeta.Name)
}

func TestGetNFSSpecWithZeroResourceLimits(t *testing.T) {
	createParams := make(map[string]string)
	createParams["nfsResourceLimitsCpuM"] = "0"
	createParams["nfsResourceLimitsMemoryMi"] = "0"

	spec, err := flavor.getNFSSpec(createParams)
	// Should handle zero values gracefully
	assert.Nil(t, err)
	assert.NotNil(t, spec)
}

func TestGetNFSSpecWithNegativeTolerationSeconds(t *testing.T) {
	createParams := make(map[string]string)
	createParams["nfsTolerationSeconds"] = "-100"

	spec, err := flavor.getNFSSpec(createParams)
	// Should handle negative values
	assert.Nil(t, err)
	assert.NotNil(t, spec)
}

func TestGetNFSSpecWithTopologyKey(t *testing.T) {
	f := &Flavor{kubeClient: fake.NewSimpleClientset()}

	tests := []struct {
		name    string
		key     string
		wantErr bool
	}{
		{name: "well-known label", key: "topology.kubernetes.io/zone"},
		{name: "unqualified label", key: "node"},
		{name: "empty", key: "", wantErr: true},
		{name: "contains a space", key: "foo bar", wantErr: true},
		{name: "too many slashes", key: "a/b/c", wantErr: true},
		{name: "empty prefix", key: "/x", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec, err := f.getNFSSpec(map[string]string{"nfsTopologyKey": tt.key})
			if tt.wantErr {
				assert.Nil(t, spec)
				assert.ErrorContains(t, err, nfsTopologyKeyParamKey)
				return
			}
			assert.Nil(t, err)
			assert.Equal(t, tt.key, spec.topologyKey)
		})
	}
}

func TestMakeNFSDeploymentWithTopologyKey(t *testing.T) {
	f := &Flavor{kubeClient: fake.NewSimpleClientset()}

	tests := []struct {
		name        string
		params      map[string]string
		expectedKey string
	}{
		{
			name:        "default key",
			params:      map[string]string{},
			expectedKey: "kubernetes.io/hostname",
		},
		{
			name:        "custom key",
			params:      map[string]string{nfsTopologyKeyParamKey: v1.LabelTopologyZone},
			expectedKey: v1.LabelTopologyZone,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec, err := f.getNFSSpec(tt.params)
			assert.Nil(t, err)

			dep := f.makeNFSDeployment("nfs-spread", spec, defaultNFSNamespace)

			constraints := dep.Spec.Template.Spec.TopologySpreadConstraints
			if !assert.Len(t, constraints, 1) {
				return
			}
			assert.Equal(t, tt.expectedKey, constraints[0].TopologyKey)
			assert.Equal(t, int32(1), constraints[0].MaxSkew)
			assert.Equal(t, v1.ScheduleAnyway, constraints[0].WhenUnsatisfiable)
			assert.Equal(t, map[string]string{"spread-by": "hpe-nfs"}, constraints[0].LabelSelector.MatchLabels)
			assert.Equal(t, "hpe-nfs", dep.Spec.Template.Labels["spread-by"])
		})
	}
}

func TestCreateNFSVolumeRejectsInvalidTopologyKey(t *testing.T) {
	client := fake.NewSimpleClientset()
	f := &Flavor{kubeClient: client}

	volume, rollback, err := f.CreateNFSVolume("pvc-invalid-topology-key", 1024, map[string]string{
		nfsTopologyKeyParamKey: "foo bar",
	}, nil)

	assert.Nil(t, volume)
	assert.False(t, rollback)
	assert.ErrorContains(t, err, nfsTopologyKeyParamKey)

	for _, action := range client.Actions() {
		if action.GetVerb() == "create" {
			assert.Equal(t, "namespaces", action.GetResource().Resource)
		}
	}
}

func TestMakeNFSDeploymentWithCustomTolerations(t *testing.T) {
	var nfsSpec NFSSpec
	nfsSpec.image = "hpestorage/nfs:v2.0"
	nfsSpec.volumeClaim = "test-pvc"
	nfsSpec.labelKey = "env"
	nfsSpec.labelValue = "test"
	nfsSpec.sourceNamespace = "test-ns"
	nfsSpec.sourceVolumeClaim = "source-pvc"
	var customToleration int64 = 600
	nfsSpec.tolerationSeconds = &customToleration

	dep := flavor.makeNFSDeployment("nfs-with-tolerations", &nfsSpec, "test-namespace")

	assert.NotNil(t, dep)
	// Should have 3 tolerations: not-ready, unreachable, and dedicated
	assert.Equal(t, 3, len(dep.Spec.Template.Spec.Tolerations))

	// Check that custom toleration seconds are applied to not-ready and unreachable tolerations
	for _, toleration := range dep.Spec.Template.Spec.Tolerations {
		if toleration.Key == "node.kubernetes.io/not-ready" || toleration.Key == "node.kubernetes.io/unreachable" {
			assert.NotNil(t, toleration.TolerationSeconds)
			assert.Equal(t, customToleration, *toleration.TolerationSeconds)
		}
	}
}

func TestGetNFSServiceAfterCreation(t *testing.T) {
	serviceName := "test-get-service"
	namespace := defaultNFSNamespace

	// create service
	err := flavor.createNFSService(serviceName, namespace)
	assert.Nil(t, err)

	// get service and validate
	service, err := flavor.getNFSService(serviceName, namespace)
	assert.Nil(t, err)
	assert.NotNil(t, service)
	assert.Equal(t, serviceName, service.ObjectMeta.Name)
	assert.Equal(t, namespace, service.ObjectMeta.Namespace)
}

func TestHandleNFSNodePublish(t *testing.T) {
	// Create test namespace
	testNamespace := "test-nfs-namespace"
	_, err := flavor.createNFSNamespace(testNamespace)
	assert.Nil(t, err)

	// Create a test PVC to simulate the NFS volume source
	testPVC := &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pvc",
			Namespace: testNamespace,
			UID:       "test-volume-id-12345",
		},
		Spec: v1.PersistentVolumeClaimSpec{
			AccessModes: []v1.PersistentVolumeAccessMode{v1.ReadWriteMany},
			Resources: v1.VolumeResourceRequirements{
				Requests: v1.ResourceList{
					v1.ResourceStorage: resource.MustParse("1Gi"),
				},
			},
		},
	}
	_, err = flavor.kubeClient.CoreV1().PersistentVolumeClaims(testNamespace).Create(context.Background(), testPVC, metav1.CreateOptions{})
	assert.Nil(t, err)

	// Create the underlying NFS PVC
	nfsPVCName := fmt.Sprintf("%s%s", nfsPrefix, testPVC.ObjectMeta.UID)
	nfsPVC := &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      nfsPVCName,
			Namespace: testNamespace,
			UID:       "nfs-pvc-uid-67890",
		},
		Spec: v1.PersistentVolumeClaimSpec{
			AccessModes: []v1.PersistentVolumeAccessMode{v1.ReadWriteOnce},
			Resources: v1.VolumeResourceRequirements{
				Requests: v1.ResourceList{
					v1.ResourceStorage: resource.MustParse("1Gi"),
				},
			},
		},
		Status: v1.PersistentVolumeClaimStatus{
			Phase: v1.ClaimBound,
		},
	}
	_, err = flavor.kubeClient.CoreV1().PersistentVolumeClaims(testNamespace).Create(context.Background(), nfsPVC, metav1.CreateOptions{})
	assert.Nil(t, err)

	// Create the underlying PV for NFS PVC
	nfsPVName := fmt.Sprintf("%s%s", pvcPrefix, nfsPVC.ObjectMeta.UID)
	nfsPV := &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: nfsPVName,
			Labels: map[string]string{
				nfsParentVolumeIDKey: string(testPVC.ObjectMeta.UID),
			},
		},
		Spec: v1.PersistentVolumeSpec{
			Capacity: v1.ResourceList{
				v1.ResourceStorage: resource.MustParse("1Gi"),
			},
			PersistentVolumeSource: v1.PersistentVolumeSource{
				CSI: &v1.CSIPersistentVolumeSource{
					Driver:       "csi.hpe.com",
					VolumeHandle: "underlying-volume-handle",
				},
			},
			ClaimRef: &v1.ObjectReference{
				Name:      nfsPVCName,
				Namespace: testNamespace,
			},
		},
	}
	_, err = flavor.kubeClient.CoreV1().PersistentVolumes().Create(context.Background(), nfsPV, metav1.CreateOptions{})
	assert.Nil(t, err)

	// Create NFS service with IPv4 cluster IP
	serviceName := nfsPVCName
	service := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      serviceName,
			Namespace: testNamespace,
			Labels:    createNFSAppLabels(),
		},
		Spec: v1.ServiceSpec{
			Type:      v1.ServiceTypeClusterIP,
			ClusterIP: "10.96.100.50",
			Selector:  createNFSAppLabels(),
			Ports: []v1.ServicePort{
				{
					Name:     "nfs",
					Port:     2049,
					Protocol: v1.ProtocolTCP,
				},
			},
		},
	}
	_, err = flavor.kubeClient.CoreV1().Services(testNamespace).Create(context.Background(), service, metav1.CreateOptions{})
	assert.Nil(t, err)

	// Test case 1: Successful mount with IPv4
	t.Run("SuccessfulMountIPv4", func(t *testing.T) {
		// Note: This test will fail without a mock chapiDriver implementation
		// as it tries to actually mount the volume. In a real test environment,
		// you would need to mock the chapiDriver.MountNFSVolume method
		volumeID := string(testPVC.ObjectMeta.UID)

		// Verify getNFSResourceNameByVolumeID works
		resourceName, err := flavor.getNFSResourceNameByVolumeID(volumeID)
		assert.Nil(t, err)
		assert.Equal(t, nfsPVCName, resourceName)

		// Verify getNFSNamespaceByVolumeID works
		namespace, err := flavor.getNFSNamespaceByVolumeID(volumeID)
		assert.Nil(t, err)
		assert.Equal(t, testNamespace, namespace)

		// Verify service can be retrieved
		svc, err := flavor.getNFSService(resourceName, testNamespace)
		assert.Nil(t, err)
		assert.NotNil(t, svc)
		assert.Equal(t, "10.96.100.50", svc.Spec.ClusterIP)
	})
}

func TestHandleNFSNodePublishIPv6(t *testing.T) {
	// Create test namespace for IPv6 test
	testNamespace := "test-nfs-ipv6-namespace"
	_, err := flavor.createNFSNamespace(testNamespace)
	assert.Nil(t, err)

	// Create a test PVC
	testPVC := &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ipv6-pvc",
			Namespace: testNamespace,
			UID:       "ipv6-volume-id-12345",
		},
		Spec: v1.PersistentVolumeClaimSpec{
			AccessModes: []v1.PersistentVolumeAccessMode{v1.ReadWriteMany},
			Resources: v1.VolumeResourceRequirements{
				Requests: v1.ResourceList{
					v1.ResourceStorage: resource.MustParse("1Gi"),
				},
			},
		},
	}
	_, err = flavor.kubeClient.CoreV1().PersistentVolumeClaims(testNamespace).Create(context.Background(), testPVC, metav1.CreateOptions{})
	assert.Nil(t, err)

	// Create the underlying NFS PVC
	nfsPVCName := fmt.Sprintf("%s%s", nfsPrefix, testPVC.ObjectMeta.UID)
	nfsPVC := &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      nfsPVCName,
			Namespace: testNamespace,
			UID:       "nfs-ipv6-pvc-uid",
		},
		Spec: v1.PersistentVolumeClaimSpec{
			AccessModes: []v1.PersistentVolumeAccessMode{v1.ReadWriteOnce},
		},
		Status: v1.PersistentVolumeClaimStatus{
			Phase: v1.ClaimBound,
		},
	}
	_, err = flavor.kubeClient.CoreV1().PersistentVolumeClaims(testNamespace).Create(context.Background(), nfsPVC, metav1.CreateOptions{})
	assert.Nil(t, err)

	// Create the underlying PV
	nfsPVName := fmt.Sprintf("%s%s", pvcPrefix, nfsPVC.ObjectMeta.UID)
	nfsPV := &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: nfsPVName,
			Labels: map[string]string{
				nfsParentVolumeIDKey: string(testPVC.ObjectMeta.UID),
			},
		},
		Spec: v1.PersistentVolumeSpec{
			Capacity: v1.ResourceList{
				v1.ResourceStorage: resource.MustParse("1Gi"),
			},
			PersistentVolumeSource: v1.PersistentVolumeSource{
				CSI: &v1.CSIPersistentVolumeSource{
					Driver:       "csi.hpe.com",
					VolumeHandle: "ipv6-volume-handle",
				},
			},
			ClaimRef: &v1.ObjectReference{
				Name:      nfsPVCName,
				Namespace: testNamespace,
			},
		},
	}
	_, err = flavor.kubeClient.CoreV1().PersistentVolumes().Create(context.Background(), nfsPV, metav1.CreateOptions{})
	assert.Nil(t, err)

	// Create NFS service with IPv6 cluster IP
	serviceName := nfsPVCName
	service := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      serviceName,
			Namespace: testNamespace,
			Labels:    createNFSAppLabels(),
		},
		Spec: v1.ServiceSpec{
			Type:      v1.ServiceTypeClusterIP,
			ClusterIP: "2001:db8::1",
			Selector:  createNFSAppLabels(),
			Ports: []v1.ServicePort{
				{
					Name:     "nfs",
					Port:     2049,
					Protocol: v1.ProtocolTCP,
				},
			},
		},
	}
	_, err = flavor.kubeClient.CoreV1().Services(testNamespace).Create(context.Background(), service, metav1.CreateOptions{})
	assert.Nil(t, err)

	// Verify service retrieval and IPv6 handling
	volumeID := string(testPVC.ObjectMeta.UID)
	resourceName, err := flavor.getNFSResourceNameByVolumeID(volumeID)
	assert.Nil(t, err)

	svc, err := flavor.getNFSService(resourceName, testNamespace)
	assert.Nil(t, err)
	assert.NotNil(t, svc)
	assert.Equal(t, "2001:db8::1", svc.Spec.ClusterIP)
}

func TestGetNFSMountOptions(t *testing.T) {
	// Test with custom mount options
	volumeContext := map[string]string{
		nfsMountOptionsKey: "rw,nolock,vers=4.1",
	}
	mountOptions := getNFSMountOptions(volumeContext)
	assert.NotNil(t, mountOptions)
	assert.Equal(t, 3, len(mountOptions))
	assert.Equal(t, "rw", mountOptions[0])
	assert.Equal(t, "nolock", mountOptions[1])
	assert.Equal(t, "vers=4.1", mountOptions[2])

	// Test with no mount options
	emptyContext := map[string]string{}
	mountOptions = getNFSMountOptions(emptyContext)
	assert.Nil(t, mountOptions)
}

// newClaimIndexerWith builds a claim indexer keyed by the "uid" index (as done
// in production via MetaUIDFunc) and pre-populates it with the given claims.
func newClaimIndexerWith(t *testing.T, claims ...*v1.PersistentVolumeClaim) cache.Indexer {
	t.Helper()
	idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{"uid": MetaUIDFunc})
	for _, c := range claims {
		if err := idx.Add(c); err != nil {
			t.Fatalf("failed to add claim to indexer: %v", err)
		}
	}
	return idx
}

// TestCheckRequestingPVCExists_Exists verifies that a live (non-terminating) PVC
// present in the indexer is reported as existing.
func TestCheckRequestingPVCExists_Exists(t *testing.T) {
	claim := &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "app-pvc",
			Namespace: "default",
			UID:       "req-uid-exists",
		},
	}
	f := &Flavor{claimIndexer: newClaimIndexerWith(t, claim)}

	err := f.checkRequestingPVCExists("req-uid-exists")
	assert.NoError(t, err)
}

// TestCheckRequestingPVCExists_Terminating verifies that a PVC with a non-zero
// DeletionTimestamp (Terminating, finalizer-held) is treated as deleted.
func TestCheckRequestingPVCExists_Terminating(t *testing.T) {
	now := metav1.NewTime(time.Now())
	claim := &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "app-pvc",
			Namespace:         "default",
			UID:               "req-uid-terminating",
			DeletionTimestamp: &now,
		},
	}
	f := &Flavor{claimIndexer: newClaimIndexerWith(t, claim)}

	err := f.checkRequestingPVCExists("req-uid-terminating")
	assert.ErrorIs(t, err, errPVCDeleted)
}

// TestCheckRequestingPVCExists_Missing verifies that a UID absent from the
// indexer is reported as deleted.
func TestCheckRequestingPVCExists_Missing(t *testing.T) {
	f := &Flavor{claimIndexer: newClaimIndexerWith(t)}

	err := f.checkRequestingPVCExists("no-such-uid")
	assert.ErrorIs(t, err, errPVCDeleted)
}

// TestDeleteNFSResources_RollbackDerivesVolumeID verifies the rollback path
// (empty volumeID) derives the volumeID from the resource name and thereby
// deletes the correctly-named Role and RoleBinding. This guards the fix for the
// previously-orphaned RBAC resources.
func TestDeleteNFSResources_RollbackDerivesVolumeID(t *testing.T) {
	const (
		uid       = "abc123"
		namespace = "hpe-nfs"
	)
	nfsResourceName := nfsPrefix + uid // "hpe-nfs-abc123"
	roleName := nfsPrefix + uid + nfsRoleSuffix
	roleBindingName := nfsPrefix + uid + nfsRoleBindingSuffix

	client := fake.NewSimpleClientset()
	f := &Flavor{kubeClient: client}

	_, err := client.RbacV1().Roles(namespace).Create(context.Background(),
		&rbac_v1.Role{ObjectMeta: metav1.ObjectMeta{Name: roleName, Namespace: namespace}},
		metav1.CreateOptions{})
	assert.NoError(t, err)
	_, err = client.RbacV1().RoleBindings(namespace).Create(context.Background(),
		&rbac_v1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: roleBindingName, Namespace: namespace}},
		metav1.CreateOptions{})
	assert.NoError(t, err)

	// Rollback path: volumeID is empty, must be derived from nfsResourceName.
	err = f.deleteNFSResources("", nfsResourceName, namespace)
	assert.NoError(t, err)

	// The correctly-named Role and RoleBinding must have been deleted.
	_, err = client.RbacV1().Roles(namespace).Get(context.Background(), roleName, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "expected role %s to be deleted", roleName)
	_, err = client.RbacV1().RoleBindings(namespace).Get(context.Background(), roleBindingName, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "expected role binding %s to be deleted", roleBindingName)
}

// TestDeleteNFSResources_RollbackDoesNotDeleteWrongRBAC verifies that with the
// derived volumeID, an RBAC object bearing the old buggy empty-volumeID name is
// NOT the target, and only the correctly-named resource is removed.
func TestDeleteNFSResources_RollbackDoesNotDeleteWrongRBAC(t *testing.T) {
	const namespace = "hpe-nfs"
	nfsResourceName := nfsPrefix + "xyz789" // "hpe-nfs-xyz789"

	// Role that would have been targeted by the OLD (buggy) empty-volumeID logic.
	buggyRoleName := nfsPrefix + "" + nfsRoleSuffix // "hpe-nfs-deployment-rollout-role"

	client := fake.NewSimpleClientset()
	f := &Flavor{kubeClient: client}

	_, err := client.RbacV1().Roles(namespace).Create(context.Background(),
		&rbac_v1.Role{ObjectMeta: metav1.ObjectMeta{Name: buggyRoleName, Namespace: namespace}},
		metav1.CreateOptions{})
	assert.NoError(t, err)

	err = f.deleteNFSResources("", nfsResourceName, namespace)
	assert.NoError(t, err)

	// The buggy-named role must remain untouched (derivation targets xyz789).
	_, err = client.RbacV1().Roles(namespace).Get(context.Background(), buggyRoleName, metav1.GetOptions{})
	assert.NoError(t, err, "buggy-named role should not have been deleted")
}

// TestDeleteNFSResources_UsesProvidedVolumeID verifies that when a non-empty
// volumeID is supplied (normal delete path), it is used as-is and the derivation
// branch is skipped.
func TestDeleteNFSResources_UsesProvidedVolumeID(t *testing.T) {
	const (
		volumeID  = "realvol"
		namespace = "hpe-nfs"
	)
	nfsResourceName := nfsPrefix + volumeID
	roleName := nfsPrefix + volumeID + nfsRoleSuffix

	client := fake.NewSimpleClientset()
	f := &Flavor{kubeClient: client}

	_, err := client.RbacV1().Roles(namespace).Create(context.Background(),
		&rbac_v1.Role{ObjectMeta: metav1.ObjectMeta{Name: roleName, Namespace: namespace}},
		metav1.CreateOptions{})
	assert.NoError(t, err)

	err = f.deleteNFSResources(volumeID, nfsResourceName, namespace)
	assert.NoError(t, err)

	_, err = client.RbacV1().Roles(namespace).Get(context.Background(), roleName, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "expected role %s to be deleted", roleName)
}

// TestDeleteNFSResources_RollbackReturnsError verifies that the rollback path reports a failed
// deletion and still deletes the nfs pvc.
func TestDeleteNFSResources_RollbackReturnsError(t *testing.T) {
	const namespace = "hpe-nfs"
	nfsResourceName := nfsPrefix + "abc123"

	client := fake.NewSimpleClientset()
	f := &Flavor{kubeClient: client}

	_, err := client.CoreV1().PersistentVolumeClaims(namespace).Create(context.Background(),
		&v1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: nfsResourceName, Namespace: namespace}},
		metav1.CreateOptions{})
	assert.NoError(t, err)
	client.PrependReactor("delete", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInternalError(fmt.Errorf("etcd timeout"))
	})

	err = f.deleteNFSResources("", nfsResourceName, namespace)
	assert.ErrorContains(t, err, "etcd timeout")

	_, err = client.CoreV1().PersistentVolumeClaims(namespace).Get(context.Background(), nfsResourceName, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "expected pvc %s to be deleted", nfsResourceName)
}

// TestDeleteNFSVolume_KeepsPVCOnError verifies that the nfs pvc, whose pv label is how a
// retried DeleteVolume finds the volume, is kept until all other resources are deleted.
func TestDeleteNFSVolume_KeepsPVCOnError(t *testing.T) {
	const (
		volumeID  = "abc123"
		namespace = "hpe-nfs"
	)
	nfsResourceName := nfsPrefix + volumeID
	ctx := context.Background()

	client := fake.NewSimpleClientset()
	f := &Flavor{kubeClient: client}

	_, err := client.CoreV1().PersistentVolumes().Create(ctx, &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-backend", Labels: map[string]string{nfsParentVolumeIDKey: volumeID}},
		Spec:       v1.PersistentVolumeSpec{ClaimRef: &v1.ObjectReference{Name: nfsResourceName, Namespace: namespace}},
	}, metav1.CreateOptions{})
	assert.NoError(t, err)
	_, err = client.CoreV1().PersistentVolumeClaims(namespace).Create(ctx,
		&v1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: nfsResourceName, Namespace: namespace}},
		metav1.CreateOptions{})
	assert.NoError(t, err)

	failed := false
	client.PrependReactor("delete", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failed {
			return false, nil, nil
		}
		failed = true
		return true, nil, apierrors.NewInternalError(fmt.Errorf("etcd timeout"))
	})

	err = f.DeleteNFSVolume(volumeID)
	assert.ErrorContains(t, err, "etcd timeout")
	_, err = client.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, nfsResourceName, metav1.GetOptions{})
	assert.NoError(t, err, "expected pvc %s to be kept", nfsResourceName)

	err = f.DeleteNFSVolume(volumeID)
	assert.NoError(t, err)
	_, err = client.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, nfsResourceName, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "expected pvc %s to be deleted", nfsResourceName)
}
