// Copyright 2020 Hewlett Packard Enterprise Development LP
package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/ioutil"
	"strings"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/hpe-storage/common-host-libs/chapi"
	"github.com/hpe-storage/common-host-libs/model"
	"github.com/hpe-storage/common-host-libs/storageprovider"
	"github.com/hpe-storage/csi-driver/pkg/flavor/vanilla"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const defaultVolumeID = "testVolID"
const defaultTargetPath = "/mnt/test"
const defaultStagingPath = "/staging"

func TestNodeGetIntEnv(t *testing.T) {
	driver := &Driver{
		name:    "fake-test-driver",
		version: "0.1",
	}
	os.Setenv("TEST1", "-1")
	os.Setenv("TEST2", "100")
	os.Setenv("TEST3", "one")
	os.Setenv("TEST4", "0")

	tests := []struct {
		name     string
		args     string
		expected int64
	}{
		{"Test for env1", "TEST1", -1},
		{"Test for env2", "TEST2", 100},
		{"Test for env3", "TEST3", 0},
		{"Test for env4", "TEST4", 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := driver.nodeGetIntEnv(tt.args); got != tt.expected {
				t.Errorf("nodeGetIntEnv() = %v, want %v", got, tt.expected)

			}
		})
	}

}

func TestKubeletRootDir(t *testing.T) {
	endpoint := "unix://" + testsocket
	volumeID := "1"
	testCases := []struct {
		name           string
		kubeletRootDir string
		expectVal      string
	}{
		{
			name:           "default path",
			kubeletRootDir: DefaultKubeletRoot,
			expectVal:      DefaultKubeletRoot + DefaultPluginMountPath + "/" + volumeID,
		},
		{
			name:           "modified path with leading slash",
			kubeletRootDir: "/var/lib/docker/kubelet/",
			expectVal:      "/var/lib/docker/kubelet/" + DefaultPluginMountPath + "/" + volumeID,
		},
		{
			name:           "modified path without leading slash",
			kubeletRootDir: "/var/lib/docker/kubelet",
			expectVal:      "/var/lib/docker/kubelet/" + DefaultPluginMountPath + "/" + volumeID,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			os.Setenv(KubeletRootDirEnvKey, tc.kubeletRootDir)
			d, _ := NewDriver("test-driver", "0.1", endpoint, "", true, "", "", false, 0, false, 0)
			expectVal := d.getDefaultMountPoint(volumeID)
			if expectVal != tc.expectVal {
				t.Fatalf("Got %s expected %s", expectVal, tc.expectVal)
			}
		})
	}

}

func TestNodeGetVolumeStats(t *testing.T) {
	endpoint := "unix://" + testsocket
	driver := &Driver{
		name:             "fake-test-driver",
		version:          "2.0",
		endpoint:         endpoint,
		storageProviders: make(map[string]storageprovider.StorageProvider),
		chapiDriver:      &chapi.FakeDriver{},
		flavor:           &vanilla.Flavor{},
	}

	tempDir, err := ioutil.TempDir("", "ngvs")
	if err != nil {
		t.Fatalf("Failed to set up temp dir: %v", err)
	}

	// setup the staging paths
	targetPath := filepath.Join(tempDir, defaultTargetPath)
	os.MkdirAll(targetPath, 0750)
	stagingPath := filepath.Join(tempDir, defaultStagingPath)
	os.MkdirAll(stagingPath, 0750)
	defer os.RemoveAll(targetPath)
	defer os.RemoveAll(stagingPath)
	defer os.RemoveAll(tempDir)

	testCases := []struct {
		name       string
		volumeID   string
		volumePath string
		expectErr  bool
	}{
		{
			name:       "normal",
			volumeID:   defaultVolumeID,
			volumePath: targetPath,
		},
		{
			name:       "no vol id",
			volumePath: targetPath,
			expectErr:  true,
		},
		{
			name:      "no vol path",
			volumeID:  defaultVolumeID,
			expectErr: true,
		},
		{
			name:       "bad vol path",
			volumeID:   defaultVolumeID,
			volumePath: "/mnt/fake",
			expectErr:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {

			req := &csi.NodeGetVolumeStatsRequest{
				VolumeId:   tc.volumeID,
				VolumePath: tc.volumePath,
			}
			_, err := driver.NodeGetVolumeStats(context.Background(), req)
			if err != nil && !tc.expectErr {
				t.Fatalf("Got unexpected err: %v", err)
			}
			if err == nil && tc.expectErr {
				t.Fatal("Did not get error but expected one")
			}
		})
	}
}

func TestValidateStorageClassBoolParam(t *testing.T) {
	endpoint := "unix://" + testsocket
	driver := &Driver{
		name:             "fake-test-driver",
		version:          "2.0",
		endpoint:         endpoint,
		storageProviders: make(map[string]storageprovider.StorageProvider),
		chapiDriver:      &chapi.FakeDriver{},
		flavor:           &vanilla.Flavor{},
	}

	testCases := []struct {
		name      string
		params    map[string]string
		expectErr bool
		errMsg    string
	}{
		{
			name:      "valid true",
			params:    map[string]string{"fsRepair": "true"},
			expectErr: false,
		},
		{
			name:      "valid false",
			params:    map[string]string{"fsRepair": "false"},
			expectErr: false,
		},
		{
			name:      "not set (empty map)",
			params:    map[string]string{},
			expectErr: false,
		},
		{
			name:      "empty string value",
			params:    map[string]string{"fsRepair": ""},
			expectErr: false,
		},
		{
			name:      "invalid - uppercase True",
			params:    map[string]string{"fsRepair": "True"},
			expectErr: true,
			errMsg:    `invalid value "True" for the fsRepair parameter`,
		},
		{
			name:      "invalid - uppercase TRUE",
			params:    map[string]string{"fsRepair": "TRUE"},
			expectErr: true,
			errMsg:    `invalid value "TRUE" for the fsRepair parameter`,
		},
		{
			name:      "invalid - uppercase FALSE",
			params:    map[string]string{"fsRepair": "FALSE"},
			expectErr: true,
			errMsg:    `invalid value "FALSE" for the fsRepair parameter`,
		},
		{
			name:      "invalid - typo Tru",
			params:    map[string]string{"fsRepair": "Tru"},
			expectErr: true,
			errMsg:    `invalid value "Tru" for the fsRepair parameter`,
		},
		{
			name:      "invalid - arbitrary string enableit",
			params:    map[string]string{"fsRepair": "enableit"},
			expectErr: true,
			errMsg:    `invalid value "enableit" for the fsRepair parameter`,
		},
		{
			name:      "invalid - yes",
			params:    map[string]string{"fsRepair": "yes"},
			expectErr: true,
			errMsg:    `invalid value "yes" for the fsRepair parameter`,
		},
		{
			name:      "invalid - 1",
			params:    map[string]string{"fsRepair": "1"},
			expectErr: true,
			errMsg:    `invalid value "1" for the fsRepair parameter`,
		},
		{
			name:      "valid true with other params",
			params:    map[string]string{"fsRepair": "true", "cpg": "SSD_r6", "accessProtocol": "iscsi"},
			expectErr: false,
		},
		{
			name:      "invalid value with other params",
			params:    map[string]string{"fsRepair": "Enable", "cpg": "SSD_r6", "accessProtocol": "iscsi"},
			expectErr: true,
			errMsg:    `invalid value "Enable" for the fsRepair parameter`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := driver.validateStorageClassBoolParam(tc.params, "fsRepair")
			if err != nil && !tc.expectErr {
				t.Fatalf("Got unexpected error: %v", err)
			}
			if err == nil && tc.expectErr {
				t.Fatal("Expected error but got none")
			}
			if err != nil && tc.expectErr && tc.errMsg != "" {
				if !strings.Contains(err.Error(), tc.errMsg) {
					t.Fatalf("Error message %q does not contain expected %q", err.Error(), tc.errMsg)
				}
			}
		})
	}
}

var blockVolumeCapability = &csi.VolumeCapability{
	AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}},
}

func TestIsVolumePublishedBlockTarget(t *testing.T) {
	driver := &Driver{chapiDriver: &chapi.FakeDriver{}}

	// A symlink is accepted as a block target, so existing device nodes can stand in for the
	// volumes without the privileges needed to create device nodes.
	testCases := []struct {
		name         string
		targetDevice string
		stagedDevice string
		published    bool
	}{
		{name: "target resolves to the staged device", targetDevice: "/dev/null", stagedDevice: "/dev/null", published: true},
		{name: "target resolves to another device", targetDevice: "/dev/zero", stagedDevice: "/dev/null", published: false},
		{name: "staged device is missing", targetDevice: "/dev/null", stagedDevice: "/dev/missing-device", published: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			targetPath := filepath.Join(t.TempDir(), "target")
			if err := os.Symlink(tc.targetDevice, targetPath); err != nil {
				t.Fatalf("Failed to set up the target path: %v", err)
			}
			stagingDev := &StagingDevice{
				VolumeID:         defaultVolumeID,
				VolumeAccessMode: model.BlockType,
				Device:           &model.Device{AltFullPathName: tc.stagedDevice},
			}

			published, err := driver.isVolumePublished(defaultVolumeID, targetPath, blockVolumeCapability, nil, stagingDev)
			if err != nil {
				t.Fatalf("Got unexpected err: %v", err)
			}
			if published != tc.published {
				t.Fatalf("Expected published to be %v but got %v", tc.published, published)
			}
		})
	}
}

func TestNodePublishVolumeReplacesStaleBlockTarget(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("creating device nodes requires root")
	}
	driver := &Driver{chapiDriver: &chapi.FakeDriver{}}

	stagedDevNum, err := deviceNumber("/dev/null")
	if err != nil {
		t.Fatalf("Failed to read the device number of the staged device: %v", err)
	}
	otherDevNum, err := deviceNumber("/dev/zero")
	if err != nil {
		t.Fatalf("Failed to read the device number of the other device: %v", err)
	}

	tempDir := t.TempDir()
	stagingPath := filepath.Join(tempDir, "staging")
	stagingDev := &StagingDevice{
		VolumeID:         defaultVolumeID,
		VolumeAccessMode: model.BlockType,
		Device:           &model.Device{SerialNumber: "serial", AltFullPathName: "/dev/null"},
	}
	if err := writeData(stagingPath, deviceInfoFileName, stagingDev); err != nil {
		t.Fatalf("Failed to set up the staged device info: %v", err)
	}
	useKernelDevices(t)
	addKernelDevice(t, fmt.Sprintf("%d:%d", unix.Major(stagedDevNum), unix.Minor(stagedDevNum)),
		map[string]string{"dm/uuid": "mpath-3serial\n"})
	// The target left behind by an earlier publish now carries the device number of another device
	targetPath := filepath.Join(tempDir, "target")
	if err := unix.Mknod(targetPath, unix.S_IFBLK|0660, int(otherDevNum)); err != nil {
		t.Fatalf("Failed to set up the stale target path: %v", err)
	}

	if err := driver.nodePublishVolume(defaultVolumeID, stagingPath, targetPath, blockVolumeCapability, nil, false, nil, nil); err != nil {
		t.Fatalf("Got unexpected err: %v", err)
	}

	targetDevNum, err := deviceNumber(targetPath)
	if err != nil {
		t.Fatalf("Failed to read the device number of the target path: %v", err)
	}
	if targetDevNum != stagedDevNum {
		t.Fatalf("Expected the target path to resolve to the staged device %d but got %d", stagedDevNum, targetDevNum)
	}
}

// liveDeviceDriver reports the given device as the device that is present on the node
type liveDeviceDriver struct {
	chapi.FakeDriver
	device  *model.Device
	err     error
	lookups int
}

func (driver *liveDeviceDriver) GetDevice(*model.Volume) (*model.Device, error) {
	driver.lookups++
	return driver.device, driver.err
}

// useKernelDevices makes the kernel report no block devices but those added with addKernelDevice
func useKernelDevices(t *testing.T) {
	realSysDevBlockDir := sysDevBlockDir
	sysDevBlockDir = t.TempDir()
	t.Cleanup(func() { sysDevBlockDir = realSysDevBlockDir })
}

// addKernelDevice makes the kernel report a block device with the given device number and files
func addKernelDevice(t *testing.T, number string, files map[string]string) {
	for file, content := range files {
		filePath := filepath.Join(sysDevBlockDir, number, file)
		if err := os.MkdirAll(filepath.Dir(filePath), 0750); err != nil {
			t.Fatalf("Failed to set up the kernel device info: %v", err)
		}
		if err := os.WriteFile(filePath, []byte(content), 0600); err != nil {
			t.Fatalf("Failed to set up the kernel device info: %v", err)
		}
	}
}

// useKernelMultipathMap makes the kernel report a multipath map with the given UUID for a device
// path that is a regular file, as a regular file has the device number 0:0
func useKernelMultipathMap(t *testing.T, uuid string) {
	useKernelDevices(t)
	addKernelDevice(t, "0:0", map[string]string{"dm/uuid": uuid + "\n", "slaves/sdx": ""})
}

// stageBlockDevice saves the device info of a block volume that is staged on the given device path
func stageBlockDevice(t *testing.T, stagingPath string, devicePath string, serialNumber string) {
	stagingDev := &StagingDevice{
		VolumeID:         defaultVolumeID,
		VolumeAccessMode: model.BlockType,
		Device: &model.Device{
			SerialNumber:    serialNumber,
			Pathname:        "dm-2",
			Major:           "252",
			Minor:           "2",
			AltFullPathName: devicePath,
			MpathName:       "mpatha",
			Slaves:          []string{"sdc"},
			TargetScope:     "volume",
		},
	}
	if err := os.WriteFile(devicePath, nil, 0600); err != nil {
		t.Fatalf("Failed to set up the device path: %v", err)
	}
	if err := writeData(stagingPath, deviceInfoFileName, stagingDev); err != nil {
		t.Fatalf("Failed to set up the staged device info: %v", err)
	}
}

func TestIsVolumeStagedRefreshesBlockDeviceInfo(t *testing.T) {
	// The staged device info holds path dm-2, minor 2 and slave sdc. The kernel reports minor 0
	// and slave sdx for the staged device, and the lookup by serial number minor 1 and slave sde.
	const kernel, lookup, unchanged = "0", "1", "2"
	slaves := map[string]string{kernel: "sdx", lookup: "sde", unchanged: "sdc"}

	testCases := []struct {
		name       string
		kernelUUID string // of the staged device
		// files of the multipath map that the kernel reports for the volume next to the staged device
		volumeMap map[string]string
		noSerial  bool
		lookupErr error
		staged    bool
		expectErr bool
		lookups   int
		minor     string
	}{
		{name: "the kernel identifies the staged device as the volume", kernelUUID: "mpath-3serial",
			staged: true, lookups: 0, minor: kernel},
		{name: "the staged device is another volume and the volume is found by serial number", kernelUUID: "mpath-3other",
			staged: true, lookups: 1, minor: lookup},
		{name: "the staged device is another volume and the volume is not found", kernelUUID: "mpath-3other",
			lookupErr: errors.New("device not found"), staged: false, lookups: 1, minor: unchanged},
		{name: "the staged device is another volume and the lookup of the volume fails", kernelUUID: "mpath-3other",
			volumeMap: map[string]string{"dm/uuid": "mpath-3serial\n", "slaves/sdy": ""},
			lookupErr: errors.New("lookup failed"), expectErr: true, lookups: 1, minor: unchanged},
		{name: "the staged device is another volume and the map of the volume has no paths", kernelUUID: "mpath-3other",
			volumeMap: map[string]string{"dm/uuid": "mpath-3serial\n"},
			lookupErr: errors.New("device not found"), staged: false, lookups: 1, minor: unchanged},
		{name: "the staged device is a partition of the volume and the volume is found by serial number", kernelUUID: "part1-mpath-3serial",
			staged: true, lookups: 1, minor: lookup},
		{name: "the staged device is an encryption mapping of the volume and the volume is found by serial number",
			kernelUUID: "CRYPT-LUKS2-0123456789abcdef0123456789abcdef-enc-3serial", staged: true, lookups: 1, minor: lookup},
		{name: "no serial number is known", kernelUUID: "mpath-3other", noSerial: true,
			expectErr: true, lookups: 0, minor: unchanged},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			stagingPath := t.TempDir()
			devicePath := filepath.Join(stagingPath, "mpatha")
			serialNumber, publishContext := "serial", map[string]string{serialNumberKey: "serial"}
			if tc.noSerial {
				serialNumber, publishContext = "", nil
			}
			stageBlockDevice(t, stagingPath, devicePath, serialNumber)
			useKernelMultipathMap(t, tc.kernelUUID)
			if tc.volumeMap != nil {
				addKernelDevice(t, "252:9", tc.volumeMap)
			}
			chapiDriver := &liveDeviceDriver{
				device: &model.Device{
					SerialNumber:    "serial",
					Pathname:        "dm-1",
					Major:           "252",
					Minor:           "1",
					AltFullPathName: devicePath,
					MpathName:       "mpatha",
					Slaves:          []string{"sde"},
				},
				err: tc.lookupErr,
			}
			driver := &Driver{chapiDriver: chapiDriver}

			staged, err := driver.isVolumeStaged(defaultVolumeID, stagingPath, "", model.BlockType, blockVolumeCapability,
				nil, publishContext, nil)
			if (err != nil) != tc.expectErr {
				t.Fatalf("Expected an error to be %v but got err: %v", tc.expectErr, err)
			}
			if staged != tc.staged {
				t.Fatalf("Expected staged to be %v but got %v", tc.staged, staged)
			}
			if chapiDriver.lookups != tc.lookups {
				t.Fatalf("Expected %d device lookup(s) by serial number but got %d", tc.lookups, chapiDriver.lookups)
			}

			saved, err := readStagedDeviceInfo(stagingPath)
			if err != nil {
				t.Fatalf("Failed to read the staged device info: %v", err)
			}
			if saved.Device.Pathname != "dm-"+tc.minor || saved.Device.Minor != tc.minor ||
				len(saved.Device.Slaves) != 1 || saved.Device.Slaves[0] != slaves[tc.minor] {
				t.Fatalf("Expected path dm-%s, minor %s and slave %s but got %+v",
					tc.minor, tc.minor, slaves[tc.minor], saved.Device)
			}
			if saved.Device.TargetScope != "volume" {
				t.Fatalf("Expected the target scope to be kept but got %q", saved.Device.TargetScope)
			}
		})
	}
}

func TestKernelDeviceWithSerialComparesWholeSerialNumber(t *testing.T) {
	const serialNumber = "60002ac00005017c0002acf80002b114"
	const endOfSerialNumber = "0002acf80002b114"

	testCases := []struct {
		name         string
		identityFile string
		identity     string
		serialNumber string
		found        bool
	}{
		{name: "multipath map", identityFile: "dm/uuid", identity: "mpath-3" + serialNumber, serialNumber: serialNumber, found: true},
		{name: "multipath map with another type of identifier and case", identityFile: "dm/uuid",
			identity: "mpath-2" + strings.ToUpper(serialNumber), serialNumber: serialNumber, found: true},
		{name: "multipath map of a longer serial number", identityFile: "dm/uuid", identity: "mpath-3" + serialNumber,
			serialNumber: endOfSerialNumber, found: false},
		{name: "NVMe namespace by NGUID", identityFile: "nguid", identity: "60002ac0-0005-017c-0002-acf80002b114",
			serialNumber: serialNumber, found: true},
		{name: "NVMe namespace by NGUID of a longer serial number", identityFile: "nguid", identity: "60002ac0-0005-017c-0002-acf80002b114",
			serialNumber: endOfSerialNumber, found: false},
		{name: "NVMe namespace by WWID", identityFile: "wwid", identity: "eui." + serialNumber, serialNumber: serialNumber, found: true},
		{name: "NVMe namespace by WWID of a longer serial number", identityFile: "wwid", identity: "eui." + serialNumber,
			serialNumber: endOfSerialNumber, found: false},
		{name: "NVMe namespace by a WWID that is not an NGUID", identityFile: "wwid", identity: "uuid." + serialNumber,
			serialNumber: serialNumber, found: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// A regular file has the device number 0:0
			devicePath := filepath.Join(t.TempDir(), "device")
			if err := os.WriteFile(devicePath, nil, 0600); err != nil {
				t.Fatalf("Failed to set up the device path: %v", err)
			}
			useKernelDevices(t)
			addKernelDevice(t, "0:0", map[string]string{tc.identityFile: tc.identity + "\n"})

			if found := kernelDeviceWithSerial(devicePath, tc.serialNumber) != nil; found != tc.found {
				t.Fatalf("Expected the device to be found to be %v but got %v", tc.found, found)
			}
		})
	}
}

func TestNodePublishVolumeRejectsBlockDeviceOfAnotherVolume(t *testing.T) {
	tempDir := t.TempDir()
	stagingPath := filepath.Join(tempDir, "staging")
	if err := os.Mkdir(stagingPath, 0750); err != nil {
		t.Fatalf("Failed to set up the staging path: %v", err)
	}
	stageBlockDevice(t, stagingPath, filepath.Join(stagingPath, "mpatha"), "serial")
	useKernelMultipathMap(t, "mpath-3other")
	driver := &Driver{chapiDriver: &liveDeviceDriver{err: errors.New("lookup failed")}}

	targetPath := filepath.Join(tempDir, "target")
	err := driver.nodePublishVolume(defaultVolumeID, stagingPath, targetPath, blockVolumeCapability, nil, false,
		map[string]string{serialNumberKey: "serial"}, nil)
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Expected a FailedPrecondition error but got: %v", err)
	}
	if _, err := os.Lstat(targetPath); !os.IsNotExist(err) {
		t.Fatalf("Expected no target path to be created, err: %v", err)
	}
}

func TestRemoveDataFileRemovesInterruptedWrite(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{deviceInfoFileName, deviceInfoFileName + tmpDataFileSuffix + "123"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0600); err != nil {
			t.Fatalf("Failed to set up %s: %v", name, err)
		}
	}

	if err := removeDataFile(dir, deviceInfoFileName); err != nil {
		t.Fatalf("Got unexpected err: %v", err)
	}

	left, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("Failed to read the directory: %v", err)
	}
	if len(left) != 0 {
		t.Fatalf("Expected the directory to be empty but found %d file(s), first: %s", len(left), left[0].Name())
	}
}

func TestRemoveDataFileKeepsInterruptedWriteOfOtherDirectory(t *testing.T) {
	// The name of the directory is a pattern that matches the name of the other directory
	root := t.TempDir()
	dir, otherDir := filepath.Join(root, "vol[1]"), filepath.Join(root, "vol1")
	tmpFileName := deviceInfoFileName + tmpDataFileSuffix + "123"
	for _, d := range []string{dir, otherDir} {
		if err := os.Mkdir(d, 0750); err != nil {
			t.Fatalf("Failed to set up %s: %v", d, err)
		}
		if err := os.WriteFile(filepath.Join(d, tmpFileName), []byte("{}"), 0600); err != nil {
			t.Fatalf("Failed to set up %s: %v", d, err)
		}
	}

	if err := os.WriteFile(filepath.Join(dir, deviceInfoFileName), []byte("{}"), 0600); err != nil {
		t.Fatalf("Failed to set up the data file: %v", err)
	}

	if err := removeDataFile(dir, deviceInfoFileName); err != nil {
		t.Fatalf("Got unexpected err: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, tmpFileName)); !os.IsNotExist(err) {
		t.Fatalf("Expected the interrupted write to be removed, err: %v", err)
	}
	if _, err := os.Stat(filepath.Join(otherDir, tmpFileName)); err != nil {
		t.Fatalf("Expected the interrupted write of the other directory to be kept, err: %v", err)
	}
}

func TestWriteDataKeepsFileCompleteWithConcurrentWriters(t *testing.T) {
	dir := t.TempDir()
	data := map[string]string{"value": strings.Repeat("x", 4096)}
	if err := writeData(dir, deviceInfoFileName, data); err != nil {
		t.Fatalf("Failed to set up the data file: %v", err)
	}

	var writers sync.WaitGroup
	for writer := 0; writer < 4; writer++ {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for write := 0; write < 50; write++ {
				if err := writeData(dir, deviceInfoFileName, data); err != nil {
					t.Errorf("Got unexpected err: %v", err)
					return
				}
			}
		}()
	}
	written := make(chan struct{})
	go func() {
		writers.Wait()
		close(written)
	}()

	for reading := true; reading; {
		select {
		case <-written:
			reading = false
		default:
		}
		content, err := os.ReadFile(filepath.Join(dir, deviceInfoFileName))
		var read map[string]string
		if err != nil || json.Unmarshal(content, &read) != nil || read["value"] != data["value"] {
			t.Fatalf("Read an incomplete data file of %d bytes, err: %v", len(content), err)
		}
	}

	left, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("Failed to read the directory: %v", err)
	}
	if len(left) != 1 {
		t.Fatalf("Expected only the data file to be left but found %d files", len(left))
	}
}
