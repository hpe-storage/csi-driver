// Copyright 2019,2025 Hewlett Packard Enterprise Development LP
// Copyright 2017 The Kubernetes Authors.

package driver

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/ioutil"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/net/context"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/resource"

	log "github.com/hpe-storage/common-host-libs/logger"
	"github.com/hpe-storage/common-host-libs/model"
	"github.com/hpe-storage/common-host-libs/stringformat"
	"github.com/hpe-storage/common-host-libs/util"
	"github.com/hpe-storage/csi-driver/pkg/flavor"
	mountutil "k8s.io/mount-utils"
	"k8s.io/utils/exec"

	"k8s.io/kubernetes/pkg/volume"
)

var (
	stageLock              sync.Mutex
	unstageLock            sync.Mutex
	ephemeralPublishLock   sync.Mutex
	ephemeralUnpublishLock sync.Mutex
)

const (
	targetPortKey = "targetPort"
)

var isWatcherEnabled = false

// Helper utility to construct default mountpoint path
func (driver *Driver) getDefaultMountPoint(id string) string {
	return fmt.Sprintf("%s/%s", driver.KubeletRootDir+DefaultPluginMountPath, id)
}

func getMountInfo(volumeID string, volCap *csi.VolumeCapability, publishContext map[string]string, mountPoint string) *Mount {
	log.Tracef(">>>>> getMountInfo, volumeID: %s, mountPath: %s", volumeID, mountPoint)
	defer log.Trace("<<<<< getMountInfo")

	// Get Mount options from the requested volume capability and read-only flag
	mountOptions := getMountOptionsFromVolCap(volCap)
	// Check if 'Read-Only' is set in the Publish context (By ControllerPublish)
	if publishContext[readOnlyKey] == trueKey {
		log.Trace("Adding'read-only' mount option from the Publish context")
		mountOptions = append(mountOptions, "ro")
	}

	// Read filesystem info from the publish context
	fsOpts := &model.FilesystemOpts{
		Type:       publishContext[fsTypeKey],
		Mode:       publishContext[fsModeKey],
		Owner:      publishContext[fsOwnerKey],
		CreateOpts: publishContext[fsCreateOptionsKey],
	}

	//mountPoint = getDefaultMountPoint(volumeID)

	return &Mount{
		MountPoint:        mountPoint,
		MountOptions:      mountOptions,
		FilesystemOptions: fsOpts,
	}
}

// getMountOptionsFromVolCap returns the mount options from the VolumeCapability if any
func getMountOptionsFromVolCap(volCap *csi.VolumeCapability) (mountOptions []string) {
	if volCap.GetMount() != nil && len(volCap.GetMount().MountFlags) != 0 {
		mountOptions = volCap.GetMount().MountFlags
	}
	return mountOptions
}

// isMounted returns true if its mounted else false
func (driver *Driver) isMounted(device *model.Device, mountPoint string) (bool, error) {
	log.Tracef(">>>>> isMounted, device: %+v, mountPoint: %s", device, mountPoint)
	defer log.Trace("<<<<< isMounted")

	// Get all mounts for device
	mounts, err := driver.chapiDriver.GetMountsForDevice(device)
	if err != nil {
		return false, status.Error(codes.Internal, fmt.Sprintf("Error retrieving mounts for the device %s: %s", device.AltFullPathName, err.Error()))
	}
	for _, mount := range mounts {
		if mount.Mountpoint == mountPoint {
			return true, nil
		}
	}
	return false, nil
}

// removeStaleBindMounts removes the stale bind mount points that are associated with the device
func (driver *Driver) removeStaleBindMounts(device *model.Device, stagingPath string) error {
	log.Tracef(">>>>> removeStaleBindMounts, device: %+v, stagingPath: %s", device, stagingPath)
	defer log.Trace("<<<<< removeStaleBindMounts")

	// Get all mounts for device
	mounts, err := driver.chapiDriver.GetMountsForDevice(device)
	if err != nil {
		return fmt.Errorf("Error retrieving mounts for the device %s", device.AltFullPathName)
	}
	for _, mount := range mounts {
		// Look for stale bind mounts if any and clean up them.
		if mount.Mountpoint != stagingPath {
			log.Warnf("Found stale bindMount %v, Attempting to unmount filesystem from target path", mount.Mountpoint)
			err := driver.chapiDriver.BindUnmount(mount.Mountpoint)
			if err != nil {
				return fmt.Errorf("Error unmounting target path %s, err: %s", mount.Mountpoint, err.Error())
			}
		}
	}
	return nil
}

// NodeStageVolume ...
//
// A Node Plugin MUST implement this RPC call if it has STAGE_UNSTAGE_VOLUME node capability.
//
// This RPC is called by the CO prior to the volume being consumed by any workloads on the node by NodePublishVolume. The Plugin SHALL assume
// that this RPC will be executed on the node where the volume will be used. This RPC SHOULD be called by the CO when a workload that wants to
// use the specified volume is placed (scheduled) on the specified node for the first time or for the first time since a NodeUnstageVolume call
// for the specified volume was called and returned success on that node.
//
// If the corresponding Controller Plugin has PUBLISH_UNPUBLISH_VOLUME controller capability and the Node Plugin has STAGE_UNSTAGE_VOLUME
// capability, then the CO MUST guarantee that this RPC is called after ControllerPublishVolume is called for the given volume on the given node
// and returns a success. The CO MUST guarantee that this RPC is called and returns a success before any NodePublishVolume is called for the given
// volume on the given node.
//
// This operation MUST be idempotent. If the volume corresponding to the volume_id is already staged to the staging_target_path, and is identical
// to the specified volume_capability the Plugin MUST reply 0 OK.
//
// If this RPC failed, or the CO does not know if it failed or not, it MAY choose to call NodeStageVolume again, or choose to call
// NodeUnstageVolume.
//
//nolint:gocyclo,revive
func (driver *Driver) NodeStageVolume(ctx context.Context, request *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	log.Tracef(">>>>> NodeStageVolume, VolumeId: %s, targetStagingPath: %s", request.VolumeId, request.StagingTargetPath)
	defer log.Tracef("<<<<< NodeStageVolume, VolumeId: %s, targetStagingPath: %s", request.VolumeId, request.StagingTargetPath)

	if request.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "Invalid volume ID specified for NodeStageVolume")
	}

	if request.StagingTargetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "Invalid staging target path specified for NodeStageVolume")
	}

	if request.VolumeCapability == nil {
		return nil, status.Error(codes.InvalidArgument, "Invalid volume capability specified for NodeStageVolume")
	}

	// Check for duplicate request. If yes, then return ABORTED
	key := fmt.Sprintf("%s:%s:%s", "NodeStageVolume", request.VolumeId, request.StagingTargetPath)
	if err := driver.HandleDuplicateRequest(key); err != nil {
		return nil, err // ABORTED
	}
	defer driver.ClearRequest(key)

	// Stage volume at the staging path of the node
	err := driver.nodeStageVolume(
		request.VolumeId,
		request.StagingTargetPath,
		driver.getDefaultMountPoint(request.VolumeId), // Default mount point for staging
		request.VolumeCapability,
		request.Secrets,
		request.PublishContext,
		request.VolumeContext,
	)
	if err != nil {
		log.Errorf("Failed to stage volume %s, err: %s", request.VolumeId, err.Error())
		return nil, err
	}

	return &csi.NodeStageVolumeResponse{}, nil
}

func (driver *Driver) nodeStageVolume(
	volumeID string,
	stagingTargetPath string,
	stagingMountPoint string,
	volumeCapability *csi.VolumeCapability,
	secrets map[string]string,
	publishContext map[string]string,
	volumeContext map[string]string) error {

	log.Tracef(">>>>> nodeStageVolume, volume %s, stagingTargetPath: %s, stagingMountPoint: %s, volumeCapability: %v, publishContext: %v, volumeContext: %v",
		volumeID, stagingTargetPath, stagingMountPoint, volumeCapability, publishContext, volumeContext)
	defer log.Trace("<<<<< nodeStageVolume")

	// Validate Volume Capability
	log.Tracef("Validating volume capability: %+v", volumeCapability)
	_, err := driver.IsValidVolumeCapability(volumeCapability)
	if err != nil {
		log.Errorf("Found unsupported volume capability %+v", volumeCapability)
		return status.Errorf(codes.InvalidArgument, "Found unsupported volume capability %+v", volumeCapability)
	}

	// Get volume access type (Block or Mount)
	volAccessType, err := driver.getVolumeAccessType(volumeCapability)
	if err != nil {
		log.Errorf("Failed to retrieve volume access type, err: %v", err.Error())
		return status.Error(codes.InvalidArgument,
			fmt.Sprintf("Failed to retrieve volume access type, %v", err.Error()))
	}

	log.Infof("NodeStageVolume requested volume %s with access type %s, targetPath %s, capability %v, publishContext %v and volumeContext %v",
		volumeID, volAccessType.String(), stagingTargetPath, volumeCapability, publishContext, volumeContext)

	// Check if volume is requested with NFS resources and intercept here
	if driver.IsNFSResourceRequest(volumeContext) {
		log.Infof("NodeStageVolume requested with NFS resources, returning success")
		return nil
	}

	if driver.IsFileRequest(volumeContext) {
		log.Infof("NodeStageVolume requested with file resources, returning success")
		return nil
	}

	// Stage the volume on the node by creating a new device with block or mount access.
	// If already staged, then validate it and return appropriate response.
	// Check if the volume has already been staged. If yes, then return here with success
	staged, err := driver.isVolumeStaged(
		volumeID,
		stagingTargetPath,
		stagingMountPoint,
		volAccessType,
		volumeCapability,
		secrets,
		publishContext,
		volumeContext,
	)
	if err != nil {
		log.Errorf("Error validating the staged info for volume %s, err: %v", volumeID, err.Error())
		return err
	}
	if staged {
		log.Infof("Volume %s has already been staged. Returning here", volumeID)
		return nil // volume already staged, do nothing and return here
	}

	if volumeContext[hostEncryptionKey] == "true" {
		if volumeContext[hostEncryptionSecretNameKey] != "" {
			log.Infof("Requested volume needs encryption. Received Secret name: %s, Secret namespace: %s",
				volumeContext[hostEncryptionSecretNameKey], volumeContext[hostEncryptionSecretNamespaceKey])

			var encPassphrase string
			encPassphrase, err = driver.getEncryptionPassphraseFromSecret(volumeContext[hostEncryptionSecretNameKey],
				volumeContext[hostEncryptionSecretNamespaceKey])
			if err != nil {
				log.Errorf("Encountered error while fetching secret - %v", err.Error())
				return status.Errorf(codes.Internal, "Encountered error while fetching encryption secret: %s", err.Error())
			}

			ctxt := make(map[string]string)
			for k, v := range publishContext {
				ctxt[k] = v
			}
			ctxt[hostEncryptionPassphraseKey] = encPassphrase
			publishContext = ctxt
		} else {
			err := fmt.Sprintf("Failed to stage volume %s - hostEncryptionSecretName must be specified when hostEncryption is true", volumeID)
			log.Errorln(err)
			return status.Error(codes.Internal,
				fmt.Sprintf("Failed to stage volume %s with error: %s", volumeID, err))
		}
	}
	// Stage volume - Create device and expose volume as raw block or mounted directory (filesystem)
	log.Tracef("NodeStageVolume staging volume %s to the staging path %s", volumeID, stagingTargetPath)
	stagingDev, err := driver.stageVolume(
		volumeID,
		stagingMountPoint,
		volAccessType,
		volumeCapability,
		secrets,
		publishContext,
		volumeContext,
	)
	if err != nil {
		return err
	}
	log.Tracef("Staged volume %s successfully, StagingDev: %#v", volumeID, stagingDev)

	// Save staged device info in the staging area
	log.Tracef("NodeStageVolume writing device info %+v to staging target path %s", stagingDev.Device, stagingTargetPath)
	if stagingDev == nil || stagingDev.Device == nil {
		return status.Errorf(codes.Internal, "Invalid staging device info. Staging device cannot be nil")
	}
	err = writeData(stagingTargetPath, deviceInfoFileName, stagingDev)
	if err != nil {
		return status.Error(codes.Internal, fmt.Sprintf("Failed to stage volume %s, err: %s", volumeID, err.Error()))
	}
	return nil
}

func (driver *Driver) getEncryptionPassphraseFromSecret(volEncryptionSecretName, volEncryptionSecretNamespace string) (string, error) {
	secret, err := driver.flavor.GetCredentialsFromSecret(volEncryptionSecretName, volEncryptionSecretNamespace)
	if err != nil {
		return "", fmt.Errorf("failed to find encryption secret for secret name %v in namespace %v",
			volEncryptionSecretName, volEncryptionSecretNamespace)
	}
	return secret[hostEncryptionPassphraseKey], err
}

// isVolumeStaged checks if the volume is already been staged on the node.
// If already staged, then returns true else false
//
//nolint:revive // TODO: fix the ununsed arguments secrets and volumeContext
func (driver *Driver) isVolumeStaged(
	volumeID string,
	stagingTargetPath string,
	stagingMountPoint string,
	volAccessType model.VolumeAccessType,
	volumeCapability *csi.VolumeCapability,
	secrets map[string]string,
	publishContext map[string]string,
	volumeContext map[string]string) (bool, error) {

	//request *csi.NodeStageVolumeRequest, volAccessType model.VolumeAccessType) (bool, error) {
	log.Tracef(">>>>> isVolumeStaged, volumeID: %s, stagingTargetPath: %s, stagingMountPoint: %s, volAccessType: %s",
		volumeID, stagingTargetPath, stagingMountPoint, volAccessType.String())
	defer log.Trace("<<<<< isVolumeStaged")

	// Check if the staged device file exists
	filePath := path.Join(stagingTargetPath, deviceInfoFileName)
	exists, _, _ := util.FileExists(filePath)
	if !exists {
		return false, nil // Not staged as file doesn't exist
	}

	// Read the device info from the staging path
	stagingDev, _ := readStagedDeviceInfo(stagingTargetPath)
	if stagingDev == nil {
		return false, nil // Not staged as device info not found
	}
	log.Tracef("Found staged device: %+v", stagingDev)

	// Check if the volume ID matches with the device info (already staged)
	if volumeID != stagingDev.VolumeID {
		log.Errorf("Volume %s is not matching with the staged volume ID %s",
			volumeID, stagingDev.VolumeID)
		return false, nil // Not staged as volume id mismatch
	}

	if volAccessType == model.MountType {
		// Check if the staged device exists. If error (i.e, device is missing), then return as 'Not staged'
		mounts, err := driver.chapiDriver.GetMountsForDevice(stagingDev.Device)
		if err != nil || len(mounts) == 0 {
			log.Infof("Device %+v not present on the host", stagingDev.Device)
			return false, nil // Not staged as device doesn't exist on the host
		}
		log.Tracef("Found %v mounts for device with serial number %v", len(mounts), stagingDev.Device.SerialNumber)

		foundMount := false
		for _, mount := range mounts {
			if stagingDev.MountInfo != nil && mount.Mountpoint == stagingDev.MountInfo.MountPoint {
				foundMount = true
				break
			}
		}
		if !foundMount {
			log.Infof("Device %+v not mounted on the host", stagingDev.Device)
			return false, nil
		}
	}

	if volAccessType == model.BlockType {
		// Check if path exists
		exists, _, _ := util.FileExists(stagingDev.Device.AltFullPathName)
		if !exists {
			log.Infof("Device path %s does not exist on the node", stagingDev.Device.AltFullPathName)
			return false, nil // Not staged yet as targetPath does not exists
		}
		confirmed, err := driver.refreshStagedBlockDevice(stagingTargetPath, stagingDev, publishContext)
		if err != nil {
			return false, status.Error(codes.Internal,
				fmt.Sprintf("Failed to refresh the staged device info for volume %s, err: %s", volumeID, err.Error()))
		}
		if !confirmed {
			return false, nil // Not staged as the staged device is not the device of this volume
		}
	}

	// Validate the requested mount details with the staged device details
	if volAccessType == model.MountType && stagingDev.MountInfo != nil {
		mountInfo := getMountInfo(volumeID, volumeCapability, publishContext, stagingMountPoint)

		log.Tracef("Checking for mount options compatibility: staged options: %v, reqMountOptions: %v",
			stagingDev.MountInfo.MountOptions, mountInfo.MountOptions)
		// Check if reqMountOptions are compatible with stagingDev mount options
		if !stringformat.StringsLookup(stagingDev.MountInfo.MountOptions, mountInfo.MountOptions) {
			// This means staging has not mounted the device with appropriate mount options for the PVC
			log.Errorf("Mount flags %v are not compatible with the staged mount options %v",
				mountInfo.MountOptions, stagingDev.MountInfo.MountOptions)
			return false, status.Error(
				codes.AlreadyExists,
				fmt.Sprintf("Volume %s has already been staged at the specified staging target_path %s but is incompatible with the specified volume_capability",
					volumeID, stagingTargetPath))
		}
		// TODO: Check for fsOpts compatibility
	}

	return true, nil
}

// refreshStagedBlockDevice confirms that the staged device of an already staged block volume is
// still the device of the volume, and brings the staged device info up to date. Device names and
// numbers are reassigned when the node reboots, and the names of NVMe devices also when their
// controllers connect again, so the values saved at stage time cannot be trusted afterwards.
// The kernel is asked first. The device is looked up by serial number only when the kernel does
// not identify the staged path as the volume, as that lookup queries multipathd under a lock
// that is shared with the teardown of devices.
// It returns false when the device of the volume is not present on the node, and an error when
// the staged device cannot be confirmed for any other reason.
func (driver *Driver) refreshStagedBlockDevice(
	stagingTargetPath string,
	stagingDev *StagingDevice,
	publishContext map[string]string) (bool, error) {

	staged := stagingDev.Device
	serialNumber := publishContext[serialNumberKey]
	if serialNumber == "" {
		serialNumber = staged.SerialNumber
	}
	if serialNumber == "" {
		// The serial number is the only identity of the volume on the node. A lookup without it
		// would return the device of any volume.
		return false, fmt.Errorf("no serial number is known for volume %s, the staged device %s cannot be confirmed",
			stagingDev.VolumeID, staged.AltFullPathName)
	}

	// Every value that can be refreshed is described, so that the log shows what changed
	describe := func() string {
		return fmt.Sprintf("path %s, %s, %s:%s, slaves %v",
			staged.Pathname, staged.AltFullPathName, staged.Major, staged.Minor, staged.Slaves)
	}
	before := describe()
	changed := false
	refresh := func(stagedValue *string, liveValue string) {
		if liveValue != "" && liveValue != *stagedValue {
			*stagedValue = liveValue
			changed = true
		}
	}
	refreshSlaves := func(liveSlaves []string) {
		if len(liveSlaves) > 0 && !sameElements(staged.Slaves, liveSlaves) {
			staged.Slaves = liveSlaves
			changed = true
		}
	}

	if kernelDev := kernelDeviceWithSerial(staged.AltFullPathName, serialNumber, staged.SerialNumber); kernelDev != nil {
		// The staged path is still the volume. Only the info of a multipath map holds values
		// that the kernel assigns: its device number and its paths.
		if kernelDev.isMultipathMap {
			major, minor := unix.Major(kernelDev.number), unix.Minor(kernelDev.number)
			refresh(&staged.Pathname, fmt.Sprintf("dm-%d", minor))
			refresh(&staged.Major, strconv.FormatUint(uint64(major), 10))
			refresh(&staged.Minor, strconv.FormatUint(uint64(minor), 10))
			refreshSlaves(kernelDev.slaves)
		}
	} else {
		// The staged path may now belong to another volume
		live, err := driver.chapiDriver.GetDevice(&model.Volume{
			SerialNumber:   serialNumber,
			AccessProtocol: publishContext[accessProtocolKey],
		})
		if err != nil || live == nil {
			// The lookup reports a device that is not present as an error as well. Staging again
			// a device that is present would remove it first, also when it is in use.
			if err != nil && kernelHasDeviceWithSerial(serialNumber) {
				return false, fmt.Errorf("the device with the serial number %s of volume %s is present on the node but its lookup failed, err: %v",
					serialNumber, stagingDev.VolumeID, err)
			}
			log.Warnf("The staged device %s does not carry the serial number %s of the volume and no device with it was found, err: %v",
				staged.AltFullPathName, serialNumber, err)
			return false, nil
		}
		// Only fields that the lookup filled in are refreshed, as not every protocol reports all of them
		refresh(&staged.Pathname, live.Pathname)
		refresh(&staged.AltFullPathName, live.AltFullPathName)
		refresh(&staged.MpathName, live.MpathName)
		refresh(&staged.Major, live.Major)
		refresh(&staged.Minor, live.Minor)
		refreshSlaves(live.Slaves)
	}
	if !changed {
		return true, nil
	}

	log.Infof("Staged device info for volume %s was stale (%s), refreshed it from the live device (%s)",
		stagingDev.VolumeID, before, describe())
	// Nothing keeps a NodeUnstageVolume call that the caller has given up on from removing the
	// staged device info just before this write, which would then save it again (CON-4959). The
	// saved info is not trusted as it is: it is confirmed as above each time it is used.
	return true, writeData(stagingTargetPath, deviceInfoFileName, stagingDev)
}

// sysDevBlockDir is where the kernel exposes the block devices by their device number
var sysDevBlockDir = "/sys/dev/block"

// kernelDevice is what the kernel reports about a block device
type kernelDevice struct {
	number         uint64   // device number
	isMultipathMap bool     // a multipath map, else an NVMe namespace
	slaves         []string // devices that the device is built on
}

// kernelDeviceWithSerial returns what the kernel reports about the device at the given path, if
// the kernel identifies that device with one of the given volume serial numbers.
// It returns nil for any other device.
func kernelDeviceWithSerial(devicePath string, serialNumbers ...string) *kernelDevice {
	devNum, err := deviceNumber(devicePath)
	if err != nil {
		return nil
	}
	device := readKernelDevice(fmt.Sprintf("%d:%d", unix.Major(devNum), unix.Minor(devNum)), serialNumbers...)
	if device != nil {
		device.number = devNum
	}
	return device
}

// kernelHasDeviceWithSerial returns true if a device that the kernel identifies with the given
// volume serial number is present on the node. A multipath map without paths does not count, as
// its paths only come back when the volume is staged again.
func kernelHasDeviceWithSerial(serialNumber string) bool {
	entries, err := os.ReadDir(sysDevBlockDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		device := readKernelDevice(entry.Name(), serialNumber)
		if device != nil && (!device.isMultipathMap || len(device.slaves) > 0) {
			return true
		}
	}
	return false
}

// readKernelDevice returns what the kernel reports about the block device with the given name
// in sysDevBlockDir, if the kernel identifies it with one of the given volume serial numbers.
// The whole serial number is compared, as the lookup of a device by serial number does: the UUID
// of a multipath map is "mpath-", one character for the type of the identifier and the serial
// number. The NGUID of an NVMe namespace is the serial number, and its WWID is "eui." and the
// serial number. It returns nil for any other device.
func readKernelDevice(name string, serialNumbers ...string) *kernelDevice {
	sysDevicePath := filepath.Join(sysDevBlockDir, name)
	for _, identityFile := range []string{"dm/uuid", "nguid", "wwid"} {
		content, err := os.ReadFile(filepath.Join(sysDevicePath, identityFile))
		if err != nil {
			continue
		}
		identity := strings.TrimSpace(string(content))
		switch identityFile {
		case "dm/uuid":
			// Any other UUID is that of a partition or an encryption mapping on top of a multipath map
			typedIdentity, isMultipathMap := strings.CutPrefix(identity, "mpath-")
			if !isMultipathMap || typedIdentity == "" {
				continue
			}
			identity = typedIdentity[1:]
		case "nguid":
			identity = strings.ReplaceAll(identity, "-", "")
		case "wwid":
			nguid, isNguid := strings.CutPrefix(identity, "eui.")
			if !isNguid {
				continue
			}
			identity = nguid
		}
		for _, serialNumber := range serialNumbers {
			if serialNumber == "" || !strings.EqualFold(identity, serialNumber) {
				continue
			}
			device := &kernelDevice{isMultipathMap: identityFile == "dm/uuid"}
			if slaves, err := os.ReadDir(filepath.Join(sysDevicePath, "slaves")); err == nil {
				for _, slave := range slaves {
					device.slaves = append(device.slaves, slave.Name())
				}
			}
			return device
		}
	}
	return nil
}

// sameElements returns true if both lists hold the same strings, in any order
func sameElements(a []string, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}

// stageVolume performs all the necessary tasks to stage the volume on the node to the staging path
func (driver *Driver) stageVolume(
	volumeID string,
	stagingMountPoint string,
	volAccessType model.VolumeAccessType,
	volCap *csi.VolumeCapability,
	secrets map[string]string,
	publishContext map[string]string,
	volumeContext map[string]string) (*StagingDevice, error) {

	log.Tracef(">>>>> stageVolume, volumeID: %s, stagingMountPoint: %s, volumeAccessType: %v, volCap: %v, publishContext: %v, volumeContext: %v",
		volumeID, stagingMountPoint, volAccessType.String(), volCap, log.MapScrubber(publishContext), volumeContext)
	defer log.Trace("<<<<< stageVolume")

	// serialize stage requests
	stageLock.Lock()
	defer stageLock.Unlock()

	// Create device for volume on the node
	device, err := driver.setupDevice(volumeID, secrets, publishContext, volumeContext)
	if err != nil {
		return nil, status.Error(codes.Internal,
			fmt.Sprintf("Error creating device for volume %s, err: %v", volumeID, err.Error()))
	}
	log.Infof("Device setup successful, Device: %+v", device)

	// Add encryption secret to the staging-device. This is required during unstage operation
	// so that encryption key can be accessed to complete the close operation on LUKS device
	var encKeySecretInfo EncryptionKeySecretInfo
	if volumeContext[hostEncryptionSecretNameKey] != "" && volumeContext[hostEncryptionKey] == trueKey {
		encKeySecretInfo.Name = volumeContext[hostEncryptionSecretNameKey]
		if volumeContext[hostEncryptionSecretNamespaceKey] != "" {
			encKeySecretInfo.Namespace = volumeContext[hostEncryptionSecretNamespaceKey]
		} else {
			return nil, status.Errorf(codes.Internal, "Secret namespace missing for secret %s related to encrypted device %s",
				volumeContext[hostEncryptionSecretNameKey], device.AltFullLuksPathName)
		}
	}

	// Construct staging device to be stored in the staging path on the node
	stagingDevice := &StagingDevice{
		VolumeID:         volumeID,
		VolumeAccessMode: volAccessType,
		Device:           device,
		EncKeySecretInfo: &encKeySecretInfo,
	}

	// If Block, then stage the volume for raw block device access
	if volAccessType == model.BlockType {
		// Do nothing
		return stagingDevice, nil
	}

	// Else Mount, then stage the volume for filesystem access
	// Get mount info from the request
	mountInfo := getMountInfo(volumeID, volCap, publishContext, stagingMountPoint)

	if mountInfo.FilesystemOptions != nil && (mountInfo.FilesystemOptions.Type == "ext2" || mountInfo.FilesystemOptions.Type == "ext3" || mountInfo.FilesystemOptions.Type == "ext4") {
		log.Infof("Checking whether the file system of the volume %s is clean or not.", volumeID)
		if !driver.chapiDriver.IsExtFileSystemClean(volumeID, device.AltFullPathName) {
			if volumeContext[fsRepairKey] != "" && volumeContext[fsRepairKey] == trueKey {
				log.Infof("Attempting to repair the file system issues of the device %s", device.AltFullPathName)
				err := driver.chapiDriver.RepairFsckFileSystem(volumeID, device)
				if err != nil {
					return nil, status.Errorf(codes.Internal, "Repairing the file system for the volume %s failed due to the error: %v", volumeID, err.Error())
				}
				log.Infof("File system is repaired for the volume %s, proceeding to mount the device %s", volumeID, device.AltFullPathName)
			} else {
				return nil, status.Errorf(codes.Internal, "Filesystem issues have been detected and will not be repaired for the volume %s as the fsRepair parameter is not set in the StorageClass", volumeID)
			}
		}
	}

	// Create Filesystem, Mount Device, Apply FS options and Apply Mount options
	mount, err := driver.chapiDriver.MountDevice(device, mountInfo.MountPoint,
		mountInfo.MountOptions, mountInfo.FilesystemOptions)
	if err != nil {
		log.Errorf("Failed to mount device %s, %v. Attempting to inspect the filesystem", device.AltFullPathName, err.Error())
		//Check whether file system is corrupted or not
		if driver.chapiDriver.IsFileSystemCorrupted(volumeID, device, mountInfo.FilesystemOptions) {
			if volumeContext[fsRepairKey] != "" && volumeContext[fsRepairKey] == trueKey {
				log.Debug(fmt.Printf("Attempting to repair the file system of the device %s", device.AltFullPathName))
				err = driver.chapiDriver.RepairFileSystem(volumeID, device, mountInfo.FilesystemOptions)
				if err != nil {
					return nil, status.Errorf(codes.Internal, "Repairing the file system for the volume %s failed due to the error: %v", volumeID, err.Error())
				}
				log.Infof("Retrying to mount after successfully reparing the file system of the volume %s", volumeID)
				mount, err = driver.chapiDriver.MountDevice(device, mountInfo.MountPoint,
					mountInfo.MountOptions, mountInfo.FilesystemOptions)
				if err != nil {
					return nil, status.Errorf(codes.Internal, "Failed to mount device %s again after successful repair: %v", device.AltFullPathName, err.Error())
				}
			} else {
				return nil, status.Errorf(codes.Internal, "Filesystem issues have been detected and will not be repaired for the volume %s as the fsRepair parameter is not set in the StorageClass", volumeID)
			}
		} else {
			return nil, status.Errorf(codes.Internal, "Filesystem intact, still failed to mount device %s: %v", device.AltFullPathName, err.Error())
		}
	}
	log.Tracef("Device %s mounted successfully, Mount: %+v", device.AltFullPathName, mount)

	// Store mount info in the staging device
	stagingDevice.MountInfo = mountInfo

	// Only inspect persistent volumes for expansion during staging
	if isEphemeral(volumeContext) == false {

		// Initialize resizeFs
		r := mountutil.NewResizeFs(exec.New())

		resizeDevicePath := device.AltFullPathName
		// Resize path selection:
		// - Encrypted (LUKS): use device.AltFullLuksPathName (enc-* mapper path).
		// - Non-encrypted: use device.AltFullPathName.
		// Example: /dev/mapper/enc-mpatha (LUKS) vs /dev/mapper/mpatha (non-LUKS).
		if device.AltFullLuksPathName != "" {
			resizeDevicePath = device.AltFullLuksPathName
		}

		log.Infof("Verify whether resize required for device path %v ", resizeDevicePath)

		// Verify device path is a valid block device before checking if resize is needed
		// This prevents errors in test scenarios with fake devices and handles edge cases
		isBlockDevice, err := driver.chapiDriver.IsBlockDevice(resizeDevicePath)
		if err != nil || !isBlockDevice {
			log.Warnf("Device path %s is not a valid block device (isBlock=%v, err=%v), skipping resize check", resizeDevicePath, isBlockDevice, err)
		} else {
			// check whether we need resize for file system
			needResize, err := r.NeedResize(resizeDevicePath, stagingMountPoint)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "Could not determine if volume %q need to be resized, error: %v", volumeID, err)
			}
			log.Infof("Need resize for filesystem: %v", needResize)

			if needResize {
				log.Infof("Resize of target path %s is required ", resizeDevicePath)
				if _, err := r.Resize(resizeDevicePath, stagingMountPoint); err != nil {
					return nil, status.Errorf(codes.Internal, "Could not resize volume %q, error :  %v", volumeID, err)
				}
				log.Infof("Resize of target path %s is successful", resizeDevicePath)
			}
		}
	}

	return stagingDevice, nil
}

//nolint:revive // TODO: fix the ununsed arguments secrets and volumeContext
func (driver *Driver) setupDevice(
	volumeID string,
	secrets map[string]string,
	publishContext map[string]string,
	volumeContext map[string]string) (*model.Device, error) {

	log.Tracef(">>>>> setupDevice, volumeID: %s, publishContext: %v", volumeID, log.MapScrubber(publishContext))
	defer log.Trace("<<<<< setupDevice")

	// TODO: Enhance CHAPI to work with a PublishInfo object rather than a volume

	discoveryIps := strings.Split(publishContext[discoveryIPsKey], ",")

	// For NVMe/TCP, set Nqn field in the model.Volume and update iqns accordingly
	var nqn string
	var iqns = []string{}
	if publishContext[accessProtocolKey] == nvmetcp {
		nqn = publishContext[targetNamesKey]
		iqns = []string{}
	} else if publishContext[accessProtocolKey] == iscsi {
		nqn = ""
		iqns = strings.Split(publishContext[targetNamesKey], ",")
	}
	volume := &model.Volume{
		SerialNumber:          publishContext[serialNumberKey],
		AccessProtocol:        publishContext[accessProtocolKey],
		Iqns:                  iqns,
		Nqn:                   nqn,
		TargetAddress:         publishContext[targetNamesKey],
		TargetPort:            publishContext[targetPortKey],
		TargetScope:           publishContext[targetScopeKey],
		LunID:                 publishContext[lunIDKey],
		DiscoveryIPs:          discoveryIps,
		ConnectionMode:        defaultConnectionMode,
		SecondaryArrayDetails: publishContext[secondaryArrayDetailsKey],
		EncryptionKey:         publishContext[hostEncryptionPassphraseKey],
	}

	// Set iSCSI CHAP credentials if configured
	if publishContext[accessProtocolKey] == iscsi {
		chapInfo, err := driver.flavor.GetChapCredentials(volumeContext)
		if err != nil {
			return nil, fmt.Errorf("Error: %s", err.Error())
		}

		if chapInfo != nil {
			volume.Chap = chapInfo
		}
	}

	// Cleanup any stale device existing before stage
	device, _ := driver.chapiDriver.GetDevice(volume)
	if device != nil {
		device.TargetScope = volume.TargetScope
		err := driver.chapiDriver.DeleteDevice(device)
		if err != nil {
			log.Warnf("Failed to cleanup stale device %s before staging, err %s", device.AltFullPathName, err.Error())
		}
	}

	// Create Device
	devices, err := driver.chapiDriver.CreateDevices([]*model.Volume{volume})
	if err != nil {
		log.Errorf("Failed to create device from publish info. Error: %s", err.Error())
		return nil, err
	}
	if len(devices) == 0 {
		log.Errorf("Failed to get the device just created for volume %s (serial: %s, protocol: %s, lun: %s)",
			volumeID, volume.SerialNumber, volume.AccessProtocol, volume.LunID)
		return nil, fmt.Errorf("unable to find the device for volume %s (serial: %s, protocol: %s, lun: %s)",
			volumeID, volume.SerialNumber, volume.AccessProtocol, volume.LunID)
	}

	// Update targetScope in stagingDevice from publishContext.
	// This is useful during unstage to let CHAPI know to disconnect target or not(GST).
	// TODO: let chapi populate targetScope on attached devices.
	if scope, ok := publishContext[targetScopeKey]; ok {
		devices[0].TargetScope = scope
	}
	// This is useful during unstage to logout of all iscsitarget sessions in case of 3PAR/Primera .
	if strings.Contains(strings.ToLower(publishContext[targetNamesKey]), "3pardata") {
		devices[0].StorageVendor = "3PARdata"
	}

	return devices[0], nil
}

// NodeUnstageVolume ...
//
// A Node Plugin MUST implement this RPC call if it has STAGE_UNSTAGE_VOLUME node capability.
//
// This RPC is a reverse operation of NodeStageVolume. This RPC MUST undo the work by the corresponding NodeStageVolume. This RPC SHALL be
// called by the CO once for each staging_target_path that was successfully setup via NodeStageVolume.
//
// If the corresponding Controller Plugin has PUBLISH_UNPUBLISH_VOLUME controller capability and the Node Plugin has STAGE_UNSTAGE_VOLUME
// capability, the CO MUST guarantee that this RPC is called and returns success before calling ControllerUnpublishVolume for the given node
// and the given volume. The CO MUST guarantee that this RPC is called after all NodeUnpublishVolume have been called and returned success for
// the given volume on the given node.
//
// The Plugin SHALL assume that this RPC will be executed on the node where the volume is being used.
//
// This RPC MAY be called by the CO when the workload using the volume is being moved to a different node, or all the workloads using the volume
// on a node have finished.
//
// This operation MUST be idempotent. If the volume corresponding to the volume_id is not staged to the staging_target_path, the Plugin MUST
// reply 0 OK.
//
// If this RPC failed, or the CO does not know if it failed or not, it MAY choose to call NodeUnstageVolume again.
//
//nolint:gocyclo,revive
func (driver *Driver) NodeUnstageVolume(ctx context.Context, request *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	log.Tracef(">>>>> NodeUnstageVolume, VolumeId: %s, targetStagingPath: %s", request.VolumeId, request.StagingTargetPath)
	defer log.Tracef("<<<<< NodeUnstageVolume, VolumeId: %s, targetStagingPath: %s", request.VolumeId, request.StagingTargetPath)

	if request.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "Invalid volume ID specified for NodeUnstageVolume")
	}

	if request.StagingTargetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "Invalid staging target path specified for NodeUnstageVolume")
	}

	// Check for duplicate request. If yes, then return ABORTED
	key := fmt.Sprintf("%s:%s:%s", "NodeUnstageVolume", request.VolumeId, request.StagingTargetPath)
	if err := driver.HandleDuplicateRequest(key); err != nil {
		return nil, err // ABORTED
	}
	defer driver.ClearRequest(key)

	// Unstage the volume from the staging area
	log.Infof("NodeUnStageVolume requested volume %s with targetPath %s", request.VolumeId, request.StagingTargetPath)
	if err := driver.nodeUnstageVolume(request.VolumeId, request.StagingTargetPath); err != nil {
		log.Errorf("Failed to unstage volume %s, err: %s", request.VolumeId, err.Error())
		return nil, err
	}

	return &csi.NodeUnstageVolumeResponse{}, nil
}

func (driver *Driver) nodeUnstageVolume(volumeID string, stagingTargetPath string) error {
	log.Tracef(">>>>> nodeUnstageVolume, volumeID: %s, stagingTargetPath: %s", volumeID, stagingTargetPath)
	defer log.Trace("<<<<< nodeUnstageVolume")

	// Check if the staged device file exists
	deviceFilePath := path.Join(stagingTargetPath, deviceInfoFileName)
	exists, _, _ := util.FileExists(deviceFilePath)
	if !exists {
		log.Infof("Volume %s not in staged state as the device info file %s does not exist. Returning here",
			volumeID, deviceFilePath)
		return nil // Already unstaged as device file doesn't exist
	}

	// Read the device info from the staging path if exists
	stagingDev, _ := readStagedDeviceInfo(stagingTargetPath)
	if stagingDev == nil {
		log.Infof("Volume %s not in staged state as the staging device info does not exist. Returning here", volumeID)
		return nil // Already unstaged as device info doesn't exist
	}
	log.Tracef("Found staged device info: %+v", stagingDev)

	device := stagingDev.Device
	if device == nil {
		return status.Error(codes.Internal,
			fmt.Sprintf("Missing device info in the staging device %v", stagingDev))
	}

	// serialize unstage requests
	unstageLock.Lock()
	defer unstageLock.Unlock()

	// If mounted, then unmount the filesystem
	if stagingDev.VolumeAccessMode == model.MountType && stagingDev.MountInfo != nil {
		// Remove the stale bindMounts if any
		if err := driver.removeStaleBindMounts(stagingDev.Device, stagingDev.MountInfo.MountPoint); err != nil {
			return status.Error(codes.Internal,
				fmt.Sprintf("Error while deleting the stale bind mounts for the staged device %v, err: %s", stagingDev, err.Error()))
		}

		// Unmount the device from the mountpoint
		_, err := driver.chapiDriver.UnmountDevice(stagingDev.Device, stagingDev.MountInfo.MountPoint)
		if err != nil {
			log.Errorf("Failed to unmount device %s from mountpoint %s, err: %s",
				device.AltFullPathName, stagingDev.MountInfo.MountPoint, err.Error())
			return status.Error(codes.Internal,
				fmt.Sprintf("Error unmounting device %s from mountpoint %s, err: %s",
					device.AltFullPathName, stagingDev.MountInfo.MountPoint, err.Error()))
		}
	}

	// If this is an encrypted device, close it
	if device.AltFullLuksPathName != "" {
		if stagingDev.EncKeySecretInfo.Name != "" {
			passPhrase, err := driver.getEncryptionPassphraseFromSecret(stagingDev.EncKeySecretInfo.Name,
				stagingDev.EncKeySecretInfo.Namespace)
			if err != nil {
				log.Errorln(err.Error())
				return status.Errorf(codes.Internal, "failed to retrieve encryption passphrase for volume: %s", err.Error())
			}
			_, _, err = util.ExecCommandOutputWithStdinArgs("cryptsetup",
				[]string{"luksClose", device.LuksPathname},
				[]string{passPhrase})
			if err != nil {
				log.Errorf("luksClose command failed with error %v", err)
				return status.Errorf(codes.Internal, "luksClose command failed with error %v", err)
			}
			log.Infof("Device %s closed successfully by luksClose command", device.LuksPathname)
		} else {
			log.Errorf("secret not present in the device-info file %s for encrypted volume", deviceFilePath)
			return status.Errorf(codes.Internal, "secret not present in the device-info file %s for encrypted volume", deviceFilePath)
		}
	}

	// Delete device
	log.Tracef("NodeUnstageVolume deleting device %+v", device)
	if err := driver.chapiDriver.DeleteDevice(device); err != nil {
		log.Errorf("Failed to delete device with path name %s.  Error: %s", device.Pathname, err.Error())
		return status.Error(codes.Internal, fmt.Sprintf("Error deleting device %s: %s", device.Pathname, err.Error()))
	}
	// Remove the device file
	removeDataFile(stagingTargetPath, deviceInfoFileName)
	return nil
}

// Returns true if the ephemeral is set to true, else returns false
func isEphemeral(volContext map[string]string) bool {
	return volContext[csiEphemeral] == trueKey
}

// Returns volume name with ephemeral prefix
func getEphemeralVolName(podName string, volumeHandle string) string {
	// Format: ephemeral-<PodName>-<VolumeHandle>
	podNameInfix := podName
	podNameLength := len(podNameInfix)
	trimSize := 32
	if podNameLength > trimSize {
		log.Infof("Truncating the actual podName '%s' infix from %d to %d chars", podName, podNameLength, trimSize)
		podNameInfix = podNameInfix[podNameLength-trimSize:] // Trim the podName to retain only the last 'n' chars
	}
	return fmt.Sprintf("%s-%s-%s", ephemeralKey, podNameInfix, volumeHandle)
}

// NodePublishVolume ...
//
// This RPC is called by the CO when a workload that wants to use the specified volume is placed (scheduled) on a node. The Plugin SHALL assume
// that this RPC will be executed on the node where the volume will be used.
//
// If the corresponding Controller Plugin has PUBLISH_UNPUBLISH_VOLUME controller capability, the CO MUST guarantee that this RPC is called after
// ControllerPublishVolume is called for the given volume on the given node and returns a success.
//
// This operation MUST be idempotent. If the volume corresponding to the volume_id has already been published at the specified target_path, and is
// compatible with the specified volume_capability and readonly flag, the Plugin MUST reply 0 OK.
//
// If this RPC failed, or the CO does not know if it failed or not, it MAY choose to call NodePublishVolume again, or choose to call
// NodeUnpublishVolume.
//
// This RPC MAY be called by the CO multiple times on the same node for the same volume with possibly different target_path and/or other arguments
// if the volume has MULTI_NODE capability (i.e., access_mode is either MULTI_NODE_READER_ONLY, MULTI_NODE_SINGLE_WRITER or MULTI_NODE_MULTI_WRITER).
// The following table shows what the Plugin SHOULD return when receiving a second NodePublishVolume on the same volume on the same node:
//
//	T1=T2, P1=P2		T1=T2, P1!=P2		T1!=T2, P1=P2			T1!=T2, P1!=P2
//
// MULTI_NODE		OK (idempotent)		ALREADY_EXISTS		OK						OK
// Non MULTI_NODE	OK (idempotent)		ALREADY_EXISTS		FAILED_PRECONDITION		FAILED_PRECONDITION
//
//nolint:revive
func (driver *Driver) NodePublishVolume(ctx context.Context, request *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	log.Tracef(">>>>> NodePublishVolume, VolumeId: %s, stagingPath: %s, targetStagingPath: %s",
		request.VolumeId, request.TargetPath, request.StagingTargetPath)
	defer log.Tracef("<<<<< NodePublishVolume, VolumeId: %s, stagingPath: %s, targetStagingPath: %s",
		request.VolumeId, request.TargetPath, request.StagingTargetPath)
	targetPath := request.TargetPath

	if request.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "Invalid volume ID specified for NodePublishVolume")
	}

	if targetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "Invalid target path specified for NodePublishVolume")
	}

	// Check if ephemeral volume request
	ephemeral := isEphemeral(request.GetVolumeContext())

	// Ephemeral volume request does not contain staging path. so skip this validation check.
	if !ephemeral && request.StagingTargetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "Invalid staging target path specified for NodePublishVolume")
	}

	if request.VolumeCapability == nil {
		return nil, status.Error(codes.InvalidArgument, "Invalid volume capability specified for NodePublishVolume")
	}

	// Check for duplicate request. If yes, then return ABORTED
	key := fmt.Sprintf("%s:%s:%s:%s", "NodePublishVolume", request.VolumeId, targetPath, request.StagingTargetPath)
	if err := driver.HandleDuplicateRequest(key); err != nil {
		return nil, err // ABORTED
	}
	defer driver.ClearRequest(key)

	// Validate Capability
	log.Tracef("Validating volume capability: %+v", request.VolumeCapability)
	_, err := driver.IsValidVolumeCapability(request.VolumeCapability)
	if err != nil {
		log.Errorf("Found unsupported volume capability %+v", request.VolumeCapability)
		return nil, status.Error(codes.InvalidArgument,
			fmt.Sprintf("Unsupported volume capability %+v specified for NodePublishVolume: %s", request.VolumeCapability, err.Error()))
	}
	// Get volume access type
	volAccessType, err := driver.getVolumeAccessType(request.VolumeCapability)
	if err != nil {
		log.Errorf("Failed to retrieve volume access type, err: %v", err.Error())
		return nil, status.Error(codes.InvalidArgument,
			fmt.Sprintf("Failed to retrieve volume access type, %v", err.Error()))
	}

	// Create target path
	if volAccessType.String() == model.MountType.String() {
		if err := util.CreateDirIfNotExists(targetPath, 0750); err != nil {
			return nil, status.Error(codes.Internal, fmt.Sprintf("Unable to create installation directory %v, %v", targetPath, err))
		}
	}

	log.Infof("NodePublishVolume requested volume %s with access type %s, targetPath %s, capability %v, publishContext %v and volumeContext %v",
		request.VolumeId, volAccessType, request.TargetPath, request.VolumeCapability, request.PublishContext, request.VolumeContext)

	// Check if volume is requested with NFS resources and intercept here
	if driver.IsNFSResourceRequest(request.VolumeContext) {
		log.Infof("NodePublish requested with NFS resources for %s", request.VolumeId)
		return driver.flavor.HandleNFSNodePublish(request)
	}

	// Check if volume is requested with File resources and intercept here
	if driver.IsFileRequest(request.VolumeContext) {
		log.Infof("NodePublish requested with file resources for %s", request.VolumeId)
		if request.PublishContext == nil {
			return nil, status.Error(codes.InvalidArgument,
				fmt.Sprintf("publish context is nil for file volume %s", request.VolumeId))
		}
		mountOptions := getMountOptionsFromVolCap(request.VolumeCapability)
		return driver.flavor.HandleFileNodePublish(request, mountOptions)
	}
	// If ephemeral volume request, then create new volume, add ACL and NodeStage/NodePublish
	if ephemeral {
		// Handle inline ephemeral volume request
		podName := request.VolumeContext[csiEphemeralPodName]
		log.Tracef("Processing request for ephemeral volume %s for pod %s with access type %s",
			request.VolumeId, podName, volAccessType.String())

		// For ephemeral volume, targetPath's parent directory will be used as 'stagingTargetPath'
		// The device info file will be placed in this directory.
		stagingTargetPath := filepath.Dir(request.TargetPath)

		// Construct ephemeral volume name from the given volume handle and podName
		volumeName := getEphemeralVolName(
			podName,          // POD Name
			request.VolumeId, // Ephemeral Volume Handle
		)
		err := driver.nodePublishEphemeralVolume(
			request.VolumeId, // Ephemeral CSI Volume Handle
			volumeName,
			stagingTargetPath,
			request.TargetPath,
			request.VolumeCapability,
			request.Secrets,
			request.Readonly,
			request.PublishContext,
			request.VolumeContext,
		)
		if err != nil {
			return nil, err
		}
		log.Infof("Successfully published the ephemeral volume %s with name %s to the target path %s",
			request.VolumeId, volumeName, request.TargetPath)
		return &csi.NodePublishVolumeResponse{}, nil
	}

	// Node publish
	err = driver.nodePublishVolume(
		request.VolumeId,
		request.StagingTargetPath,
		request.TargetPath,
		request.VolumeCapability,
		request.Secrets,
		request.Readonly,
		request.PublishContext,
		request.VolumeContext,
	)
	if err != nil {
		log.Errorf("Failed to node publish volume %s, err: %s", request.VolumeId, err.Error())
		return nil, err
	}

	log.Infof("Successfully published the volume %s to the target path %s",
		request.VolumeId, request.TargetPath)

	return &csi.NodePublishVolumeResponse{}, nil
}

//nolint:revive // TODO: fix the ununsed arguments secrets and volumeContext
func (driver *Driver) nodePublishVolume(
	volumeID string,
	stagingTargetPath string,
	targetPath string,
	volumeCapability *csi.VolumeCapability,
	secrets map[string]string,
	readOnly bool,
	publishContext map[string]string,
	volumeContext map[string]string) error {

	log.Tracef(">>>>> nodePublishVolume, volumeID: %s, stagingTargetPath: %s, targetPath: %s",
		volumeID, stagingTargetPath, targetPath)
	defer log.Trace("<<<<< nodePublishVolume")

	// Read device info from the staging area
	stagingDev, err := readStagedDeviceInfo(stagingTargetPath)
	if err != nil {
		return status.Error(codes.FailedPrecondition,
			fmt.Sprintf("Staging target path %s not set, err: %s", stagingTargetPath, err.Error()))
	}
	if stagingDev == nil {
		return status.Error(codes.FailedPrecondition,
			fmt.Sprintf("Staging device is not configured at the staging path %s", stagingTargetPath))
	}

	// NodeStageVolume is not called again for a volume that is already staged on the node, so the
	// staged device of a block volume is confirmed here as well before it is given to a pod
	if stagingDev.VolumeAccessMode == model.BlockType && stagingDev.Device != nil {
		confirmed, err := driver.refreshStagedBlockDevice(stagingTargetPath, stagingDev, publishContext)
		if err != nil {
			return status.Error(codes.Internal,
				fmt.Sprintf("Failed to refresh the staged device info for volume %s, err: %s", volumeID, err.Error()))
		}
		if !confirmed {
			return status.Error(codes.FailedPrecondition,
				fmt.Sprintf("The device of volume %s is not present on the node, the staged device %s is not that device",
					volumeID, stagingDev.Device.AltFullPathName))
		}
	}

	// Check if the volume has already published on the targetPath.
	// If published, then return success, else perform bind-mount operation.
	published, err := driver.isVolumePublished(
		volumeID,
		targetPath,
		volumeCapability,
		publishContext,
		stagingDev,
	)
	if err != nil {
		log.Errorf("Error while validating the published info for volume %s, err: %v",
			volumeID, err.Error())
		return err
	}
	if published {
		log.Infof("The target path %s has already been published for volume %s. Returning here",
			targetPath, volumeID)
		return nil // VOLUME TARGET ALREADY PUBLISHED
	}

	// Get volume access type
	volAccessType, err := driver.getVolumeAccessType(volumeCapability)
	if err != nil {
		log.Errorf("Error retrieving volume access type, err: %v", err.Error())
		return err
	}

	// If Block, then stage the volume for raw block device access
	if volAccessType.String() == model.BlockType.String() {
		log.Tracef("Publishing the volume for raw block access (create block device), devicePath: %s, targetPath: %v",
			stagingDev.Device.AltFullPathName, targetPath)

		// Note: Bind-mount is not allowed for raw block device as there is no filesystem on it.
		// Retrieve major/minor from the actual device node (works for NVMe, iSCSI, FC)
		var devStat unix.Stat_t
		if err := unix.Stat(stagingDev.Device.AltFullPathName, &devStat); err != nil {
			errMsg := fmt.Sprintf("Failed to stat device to create %s from the device path %s, err: %v",
				targetPath, stagingDev.Device.AltFullPathName, err.Error())
			log.Error("Error: ", errMsg)
			return status.Error(codes.Internal, errMsg)
		}

		// Check if target path block device to the mpath device already exists
		exists, blockDevice, _ := util.IsFileBlockDevice(targetPath)
		if blockDevice {
			targetDevNum, err := deviceNumber(targetPath)
			if err == nil && targetDevNum == uint64(devStat.Rdev) {
				errMsg := fmt.Sprintf("Target path %s already published as block device to the mpath device %s", targetPath, stagingDev.Device.AltFullPathName)
				log.Error("Error: ", errMsg)
				return status.Error(codes.Internal, errMsg)
			}
			// The target was created before the device numbers were reassigned (for example by a
			// node reboot) and may now resolve to another volume. It must never be reused.
			log.Warnf("Replacing the stale block device at target path %s as it does not resolve to the staged device %s",
				targetPath, stagingDev.Device.AltFullPathName)
			if err := os.Remove(targetPath); err != nil {
				return status.Error(codes.Internal,
					fmt.Sprintf("Error removing the stale target block device %s, err: %s", targetPath, err.Error()))
			}
		} else if exists {
			// Remove the target path before creating the symlink
			log.Tracef("Removing the target block device %s before creating block device to the mpath device", targetPath)
			if err := util.FileDelete(targetPath); err != nil {
				return status.Error(codes.Internal,
					fmt.Sprintf("Error removing the target block device %s before creating block device to the mpath device, err: %s",
						targetPath, err.Error()))
			}
		}

		rawDeviceMajor := int(unix.Major(uint64(devStat.Rdev)))
		rawDeviceMinor := int(unix.Minor(uint64(devStat.Rdev)))

		rawDeviceMode := uint32(unix.S_IFBLK | 0660)
		rawDeviceMM := int(unix.Mkdev(uint32(rawDeviceMajor), uint32(rawDeviceMinor)))

		// Create block device
		if err := unix.Mknod(targetPath, rawDeviceMode, rawDeviceMM); err != nil {
			errMsg := fmt.Sprintf("Failed to create block device %s to the device path %s, err: %v",
				targetPath, stagingDev.Device.AltFullPathName, err.Error())
			log.Error("Error: ", errMsg)
			return status.Error(codes.Internal, errMsg)
		}
	} else {
		log.Tracef("Publishing the volume for filesystem access, stagedPath: %s, targetPath: %v",
			stagingDev.MountInfo.MountPoint, targetPath)
		// Publish: Bind mount the staged mountpoint on the target path
		if err = driver.chapiDriver.BindMount(stagingDev.MountInfo.MountPoint, targetPath, false); err != nil {
			return status.Error(codes.Internal,
				fmt.Sprintf("Failed to publish volume %s to the target path %s, err: %v",
					volumeID, targetPath, err.Error()))
		}
	}
	return nil
}

// retry the rollback on failure
func (driver *Driver) retryRollbackEphemeralVolume(
	volumeHandle string,
	volumeName string,
	secrets map[string]string,
	stagingTargetPath string,
	targetPath string) error {

	try := 0
	maxTries := 10
	for {
		err := driver.rollbackEphemeralVolume(
			volumeHandle,
			volumeName,
			secrets,
			stagingTargetPath,
			targetPath,
		)
		if err != nil {
			if try < maxTries {
				try++
				log.Tracef("Retry attempt %d unsuccessful. Pending retries %d", try, maxTries-try)
				time.Sleep(time.Duration(try) * time.Second)
				continue
			}
			log.Errorf("Unable to rollback ephemeral volume %s after %d retries", volumeName, maxTries)

			// Destroy the volume
			log.Infof("Attempting to destroy ephemeral volume %s", volumeName)
			delErr := driver.DeleteVolumeByName(volumeName, secrets, true)
			if delErr != nil {
				log.Errorf("Unable to destroy ephemeral volume %s from the backend via CSP, err: %s",
					volumeName, err.Error())
				// Not returning the delete error here
			}
			return err
		}
		return nil
	}
}

func (driver *Driver) rollbackEphemeralVolume(
	volumeHandle string,
	volumeName string,
	secrets map[string]string,
	stagingTargetPath string,
	targetPath string) error {

	log.Tracef(">>>>> rollbackEphemeralVolume, volumeID: %s, stagingTargetPath: %s, targetPath: %s",
		volumeHandle, stagingTargetPath, targetPath)
	defer log.Trace("<<<<< rollbackEphemeralVolume")

	// Node Unpublish node (umount)
	err := driver.nodeUnpublishVolume(targetPath)
	if err != nil {
		log.Errorf("Error node unpublishing the volume %s, err: %s", volumeHandle, err.Error())
		return err
	}
	log.Tracef("Successfully node unpublished volume %s from targetPath %s", volumeHandle, targetPath)

	// Node Unstage (remove device and staging unmount)
	err = driver.nodeUnstageVolume(volumeHandle, stagingTargetPath)
	if err != nil {
		log.Errorf("Error node unstaging the volume %s, err: %s", volumeHandle, err.Error())
		return err
	}
	log.Tracef("Successfully node unstaged volume %s from targetPath %s", volumeHandle, targetPath)

	// Get the volume if exists
	volume, err := driver.GetVolumeByName(volumeName, secrets)
	if err != nil {
		log.Error("err: ", err.Error())
		return err
	}

	// Remove ACL and then destroy volume
	if volume != nil {
		// Get node info
		nodeID, err := driver.nodeGetInfo()
		if err != nil {
			log.Errorf("err: %s", err.Error())
			return err
		}
		// Unpublish controller for the nodeID
		err = driver.controllerUnpublishVolume(volume.ID, nodeID, secrets)
		if err != nil {
			log.Errorf("Error controller unpublishing the volume %s, err: %s", volume.ID, err.Error())
			return err
		}
		log.Tracef("Successfully controller unpublished volume %s from targetPath %s", volumeHandle, targetPath)

		// Destroy volume permanently from the backend
		log.Infof("Destroying the volume %s with id %s", volumeName, volume.ID)
		err = driver.deleteVolume(volume.ID, secrets, true)
		if err != nil {
			log.Errorf("Error destroying the volume %s with ID %s, err: %s",
				volumeName, volume.ID, err.Error())
			return err
		}
		log.Tracef("Successfully destroyed volume %s with id %s from targetPath %s", volumeName, volume.ID, targetPath)
	}
	// Remove ephemeral data file as volume does not exists anymore
	removeDataFile(stagingTargetPath, ephemeralDataFileName)

	// Delete DB entry
	if err := driver.RemoveFromDB(volume.Name); err != nil {
		return err
	}
	return nil
}

func (driver *Driver) getEphemeralVolumeSecret(volumeHandle string, volumeContext map[string]string) (map[string]string, *Secret, error) {
	log.Tracef(">>>>> getEphemeralVolumeSecret, volumeHandle: %s, volumeContext: %v", volumeHandle, volumeContext)
	defer log.Trace("<<<<< getEphemeralVolumeSecret")

	var secretRef *Secret
	// Get the secret reference from volume context if specified
	if volumeContext[secretNameKey] != "" && volumeContext[secretNamespaceKey] != "" {
		log.Tracef("Extract the secret reference from volume context for volume %s", volumeHandle)
		secretRef = &Secret{
			Name:      volumeContext[secretNameKey],
			Namespace: volumeContext[secretNamespaceKey],
		}
	} else {
		log.Tracef("Fetch the secret reference from POD for volume %s", volumeHandle)
		// POD name and namespace
		podName := volumeContext[csiEphemeralPodName]
		podNamespace := volumeContext[csiEphemeralPodNamespace]

		volSecretName, err := driver.flavor.GetEphemeralVolumeSecretFromPod(volumeHandle, podName, podNamespace)
		if err != nil {
			return nil, nil, status.Error(codes.InvalidArgument,
				fmt.Sprintf("Failed to fetch secret for ephemeral volume %s from pod %s/%s, %s",
					volumeHandle, podName, podNamespace, err.Error()))
		}
		secretRef = &Secret{
			Name:      volSecretName,
			Namespace: podNamespace,
		}
	}
	secrets, err := driver.flavor.GetCredentialsFromSecret(secretRef.Name, secretRef.Namespace)
	if err != nil {
		log.Errorf("Failed to fetch credentials from secret %s/%s for ephemeral volume %s, %s",
			secretRef.Name, secretRef.Namespace, volumeHandle, err.Error())
		return nil, nil, err
	}
	return secrets, secretRef, nil
}

//nolint:unused
func (driver *Driver) getEncryptedVolumeSecret(volumeHandle string, secretName, secretNamespace string) (map[string]string, *Secret, error) {
	log.Tracef(">>>>> getEncryptedVolumeSecret, volumeHandle: %s, secretName: %s, secretNamespace: %s", volumeHandle, secretName, secretNamespace)
	defer log.Trace("<<<<< getEncryptedVolumeSecret")

	var secretRef *Secret
	// Get the secret reference from volume context if specified
	if secretName != "" && secretNamespace != "" {
		log.Tracef("Extract the secret reference from volume context for volume %s", volumeHandle)
		secretRef = &Secret{
			Name:      secretName,
			Namespace: secretNamespace,
		}
		secrets, err := driver.flavor.GetCredentialsFromSecret(secretRef.Name, secretRef.Namespace)
		if err != nil {
			log.Errorf("Failed to fetch credentials from secret %s/%s for encrypted volume %s, %s",
				secretRef.Name, secretRef.Namespace, volumeHandle, err.Error())
			return nil, nil, err
		}
		return secrets, secretRef, nil
	}
	return nil, nil, nil
}

func (driver *Driver) nodePublishEphemeralVolume(
	volumeHandle string,
	volumeName string,
	stagingTargetPath string,
	targetPath string,
	volumeCapability *csi.VolumeCapability,
	secrets map[string]string,
	readOnly bool,
	publishContext map[string]string,
	volumeContext map[string]string) error {

	log.Tracef(">>>>> nodePublishEphemeralVolume, volumeHandle: %s, targetPath: %s, volumeCapability: %v, readOnly: %v, volumeContext: %v, publishContext: %v",
		volumeHandle, targetPath, volumeCapability, readOnly, volumeContext, publishContext)
	defer log.Trace("<<<<< nodePublishEphemeralVolume")

	// serialize inline ephemeral volume NodePublish() requests
	ephemeralPublishLock.Lock()
	defer ephemeralPublishLock.Unlock()

	podUID := volumeContext[csiEphemeralPodUID]
	// POD UID must be provided in the request
	if podUID == "" {
		log.Errorf("Missing POD uid in the volume context for volume %s", volumeName)
		return status.Error(codes.InvalidArgument,
			fmt.Sprintf("NodePublish of ephemeral volume %s failed due to missing POD uid in the request", volumeHandle))
	}

	// Get Secret
	secrets, secretRef, err := driver.getEphemeralVolumeSecret(volumeHandle, volumeContext)
	if err != nil {
		return status.Error(codes.InvalidArgument,
			fmt.Sprintf("Failed to node publish ephemeral volume %s, %s", volumeHandle, err.Error()))
	}

	// Create and Publish inline ephemeral volume
	log.Infof("Provisioning ephemeral volume %s with name %s for pod %s", volumeHandle, volumeName, podUID)
	err = driver.createPublishEphemeralVolume(
		volumeHandle,
		volumeName,
		stagingTargetPath,
		targetPath,
		volumeCapability,
		secrets,
		secretRef,
		readOnly,
		publishContext,
		volumeContext,
	)
	if err != nil {
		log.Errorf("Failed to node publish ephemeral volume %s, attempting to rollback, err: %s", volumeName, err.Error())
		if status.Code(err) == codes.AlreadyExists {
			log.Errorf("Failed to rollback ephemeral volume %s, err: %s", volumeName, err.Error())
			return err
		}
		// Attempt rollback
		rbErr := driver.retryRollbackEphemeralVolume(
			volumeHandle,
			volumeName,
			secrets,
			stagingTargetPath,
			targetPath,
		)
		if rbErr != nil {
			log.Errorf("Failed to rollback ephemeral volume %s, err: %s", volumeName, rbErr.Error())
			// Returning both original error + rollback error
			return status.Error(codes.Internal,
				fmt.Sprintf("%s, %s", err.Error(), rbErr.Error()))
		}
		log.Infof("Rollback successful for ephemeral volume %s", volumeName)
		return err
	}
	return nil
}

func (driver *Driver) createPublishEphemeralVolume(
	volumeHandle string,
	volumeName string,
	stagingTargetPath string,
	targetPath string,
	volumeCapability *csi.VolumeCapability,
	secrets map[string]string,
	secretRef *Secret,
	readOnly bool,
	publishContext map[string]string,
	volumeContext map[string]string) error {

	log.Tracef(">>>>> createPublishEphemeralVolume, volumeName: %s, stagingTargetPath: %s, targetPath: %s",
		volumeName, stagingTargetPath, targetPath)
	defer log.Trace("<<<<< createPublishEphemeralVolume")

	// Do the following for ephemeral inline volume:
	// 		1) Create new volume using volume context parameters
	// 		2) Controller publish volume (Add ACL)
	// 		3) Stage volume on the node
	//			-	Create device
	//			- 	Mount to the target path using mount options and read-only flag)
	//			-	Persist the staged device info within the POD directory path (targetPath's parent directory).
	//		4) Publish volume on the node (Validates if device is mounted on the targetPath)

	// Create new inline volume
	volume, err := driver.createEphemeralVolume(
		volumeHandle,
		volumeName,
		stagingTargetPath,
		volumeCapability,
		secrets,
		secretRef,
		volumeContext,
	)
	if err != nil {
		log.Errorf("Failed to provision ephemeral volume %s with name %s, %s", volumeHandle, volumeName, err.Error())
		return err
	}

	// Get Node Info
	var nodeID string
	nodeID, err = driver.nodeGetInfo()
	if err != nil {
		log.Tracef("Failed to get node info, err: %s", err.Error())
		return status.Error(codes.Internal,
			fmt.Sprintf("Failed to node publish ephemeral volume %s with id %s, err: %s",
				volumeName, volume.ID, err.Error()))
	}

	// Controller publish volume by adding ACL
	publishContext, err = driver.controllerPublishVolume(
		volume.ID,
		nodeID,
		secrets,
		volumeCapability,
		readOnly,
		volumeContext,
	)
	if err != nil {
		log.Errorf("Error controller publishing volume %s (id: %s), err: %s",
			volumeName, volume.ID, err.Error())
		return err
	}
	log.Infof("Successfully controller published ephemeral volume %s (id: %s) with publishContext %+v",
		volumeName, volume.ID, publishContext)

	// Node stage volume (Publish to Node)
	err = driver.nodeStageVolume(
		volume.ID,
		stagingTargetPath,
		targetPath, // Mountpoint
		volumeCapability,
		secrets,
		publishContext,
		volumeContext,
	)
	if err != nil {
		log.Errorf("Failed to node stage volume %s (id: %s), err: %s",
			volumeName, volume.ID, err.Error())
		return err
	}
	log.Infof("Successfully node staged ephemeral volume %s (id: %s) on stagingTargetPath %s",
		volumeName, volume.ID, stagingTargetPath)

	// Node publish volume. This will ensure that the ephemeral volume is published to the node.
	err = driver.nodePublishVolume(
		volume.ID,
		stagingTargetPath,
		targetPath,
		volumeCapability,
		secrets,
		readOnly,
		publishContext,
		volumeContext,
	)
	if err != nil {
		log.Errorf("Failed to node publish volume %s (id: %s), err: %s",
			volumeName, volume.ID, err.Error())
		return err
	}
	log.Infof("Successfully node published ephemeral volume %s (id: %s) on targetPath %s",
		volumeName, volume.ID, targetPath)
	return nil
}

// deviceNumber returns the device number of the device node at the given path. Symlinks are followed.
func deviceNumber(devicePath string) (uint64, error) {
	var devStat unix.Stat_t
	if err := unix.Stat(devicePath, &devStat); err != nil {
		return 0, err
	}
	return uint64(devStat.Rdev), nil
}

// isVolumePublished returns true if the volume is already published, else returns false
func (driver *Driver) isVolumePublished(
	volumeID string,
	targetPath string,
	volumeCapability *csi.VolumeCapability,
	publishContext map[string]string,
	stagingDev *StagingDevice) (bool, error) {

	log.Tracef(">>>>> isVolumePublished, volumeID: %s, targetPath: %s, volumeCapability: %v, publishContext: %v, stagingDev: %+v",
		volumeID, targetPath, volumeCapability, publishContext, stagingDev)
	defer log.Trace("<<<<< isVolumePublished")

	// Check for volume ID match with the staged device info
	if stagingDev.VolumeID != volumeID {
		return false, nil // Not published yet as volume id mismatch
	}
	if stagingDev.Device == nil {
		return false, nil // Not published yet as device info not found
	}

	// If Block, then check if the target path exists on the node
	if stagingDev.VolumeAccessMode == model.BlockType {
		// Check if the device already published (softlink) to the target path
		log.Tracef("Checking if the device %s already published to the target path %s",
			stagingDev.Device.AltFullPathName, targetPath)
		// Check if path exists
		exists, _, _ := util.FileExists(targetPath)
		if !exists {
			log.Tracef("Target path %s does not exist on the node", targetPath)
			return false, nil // Not published yet as targetPath does not exists
		}

		// Check if target path is a block device
		_, blockDevice, _ := util.IsFileBlockDevice(targetPath)
		if !blockDevice {
			log.Tracef("Target path %s is not a block device to the mpath device %s", targetPath, stagingDev.Device.AltFullPathName)
			return false, nil // Not published yet as symlink does not exists
		}

		// A device node keeps the major:minor it was created with, and those are reassigned when
		// the node reboots. Treat the target as published only if it still resolves to the staged device.
		targetDevNum, err := deviceNumber(targetPath)
		if err != nil {
			log.Warnf("Target path %s does not resolve to a device, err: %v", targetPath, err.Error())
			return false, nil // Not published as the target is stale
		}
		stagedDevNum, err := deviceNumber(stagingDev.Device.AltFullPathName)
		if err != nil {
			log.Warnf("Staged device %s is not present on the node, err: %v", stagingDev.Device.AltFullPathName, err.Error())
			return false, nil // Cannot be published as the staged device is missing
		}
		if targetDevNum != stagedDevNum {
			log.Warnf("Target path %s resolves to device %d:%d but the staged device %s is %d:%d",
				targetPath, unix.Major(targetDevNum), unix.Minor(targetDevNum),
				stagingDev.Device.AltFullPathName, unix.Major(stagedDevNum), unix.Minor(stagedDevNum))
			return false, nil // Not published as the target is stale
		}

		log.Tracef("Target path %s exists on the node", targetPath)
		return true, nil // Published
	}

	// Else Mount:
	// Check if the volume already published (bind-mounted) to the target path
	log.Tracef("Checking if the volume %s already bind-mounted to the target path %s",
		volumeID, targetPath)
	mounted, err := driver.isMounted(stagingDev.Device, targetPath)
	if err != nil {
		log.Errorf("Error while checking if device %s is bind-mounted to target path %s, Err: %s",
			stagingDev.Device.AltFullPathName, targetPath, err.Error())
		return false, err
	}
	if !mounted {
		log.Tracef("Mountpoint %s is not bind-mounted yet", targetPath)
		return false, nil // Not published yet as bind-mount path does not exist
	}

	// If mount access type, then validate the requested mount details with the staged device details
	if stagingDev.MountInfo != nil {
		// Get mount info
		mountInfo := getMountInfo(volumeID, volumeCapability, publishContext, targetPath)

		// Check if reqMountOptions are compatible with staged device's mount options
		log.Tracef("Checking for mount options compatibility: staged options: %v, reqMountOptions: %v",
			stagingDev.MountInfo.MountOptions, mountInfo.MountOptions)
		if !stringformat.StringsLookup(stagingDev.MountInfo.MountOptions, mountInfo.MountOptions) {
			// This means staging has not mounted the device with appropriate mount options for the PVC
			log.Errorf("Mount flags %v are not compatible with the staged mount options %v",
				mountInfo.MountOptions, stagingDev.MountInfo.MountOptions)
			return false, status.Error(codes.AlreadyExists,
				fmt.Sprintf("Volume %s has already been published at the specified staging target_path %s but is incompatible with the specified volume_capability and readonly flag",
					volumeID, targetPath))
		}
		// TODO: Check for fsOpts compatibility
	}
	return true, nil // Published
}

// If not exists, create a new volume.
// If already exists, then it must match with the ephemeral data file contents. If mismatch, then force recreate.
func (driver *Driver) createEphemeralVolume(
	volumeHandle string,
	volumeName string,
	stagingTargetPath string,
	volumeCapability *csi.VolumeCapability,
	secrets map[string]string,
	secretRef *Secret,
	volumeContext map[string]string) (*model.Volume, error) {

	log.Tracef(">>>>> createEphemeralVolume, volumeName: %s, stagingTargetPath: %s", volumeName, stagingTargetPath)
	defer log.Trace("<<<<< createEphemeralVolume")

	// Create DB entry
	dbKey := volumeName
	if err := driver.AddToDB(dbKey, Pending); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	defer driver.RemoveFromDBIfPending(dbKey)

	// Volume size (Default value will be used if 'sizeInGiB' parameter is unspecified)
	sizeInBytes := defaultVolumeSize

	// Get the volume size from the volume context if specified
	sizeStr := volumeContext[sizeKey]
	if sizeStr != "" {
		volSize := resource.MustParse(sizeStr)
		sizeInBytes = volSize.Value()
		log.Infof("Ephemeral volume %s requested with size %s (%v)", volumeName, sizeStr, sizeInBytes)
	}

	// Construct volume capabitilities to pass to createVolume()
	volCapabilities := []*csi.VolumeCapability{
		volumeCapability,
	}

	// POD information
	podData := &POD{
		UID:       volumeContext[csiEphemeralPodUID],
		Name:      volumeContext[csiEphemeralPodName],
		Namespace: volumeContext[csiEphemeralPodNamespace],
	}

	// Check if the volume with same name already exists
	existingVolume, err := driver.GetVolumeByName(volumeName, secrets)
	if err != nil {
		log.Errorf("Error while trying to check if ephemeral volume %s already exists, err: %s", volumeName, err.Error())
		return nil, status.Error(codes.Internal,
			fmt.Sprintf("NodePublish of ephemeral volume %s failed, %s", volumeName, err.Error()))
	}
	if existingVolume != nil {
		// If volume already exists, then match the ephemeral data from the staging path
		ephemeralData, err := loadEphemeralData(stagingTargetPath, ephemeralDataFileName)
		if err != nil {
			return nil, status.Error(codes.Internal,
				fmt.Sprintf("Failed to load ephemeral data from staging path %s/%s for volume %s, %s",
					stagingTargetPath, ephemeralDataFileName, volumeHandle, err.Error()))
		}
		if ephemeralData != nil {
			// Check if the ephemeralData matches with the requested volumeHandle
			if ephemeralData.VolumeHandle == volumeHandle && ephemeralData.PodData.UID == podData.UID {
				log.Infof("Volume %s already provisioned and the ephemeral data file exists, returning here", volumeName)
				return existingVolume, nil // Already created and ephemeral data file is updated.
			}
		}
		// Force destroy the pre-existing volume and continue to re-create new volume.
		log.Infof("Volume with name %s already exists without ephemeral data file, attempting to force destroy", volumeName)
		err = driver.deleteVolume(existingVolume.ID, secrets, true)
		if err != nil {
			return nil, status.Error(codes.AlreadyExists,
				fmt.Sprintf("Failed to provision ephemeral volume %s, unable to destroy pre-existing volume with id %s, %s",
					volumeName, existingVolume.ID, err.Error()))
		}
		log.Infof("Successfully destroyed the pre-existing ephemeral volume %s with id %s", volumeName, existingVolume.ID)
	}

	// Create a new volume
	csiVolume, err := driver.createVolume(
		volumeName,
		sizeInBytes,
		volCapabilities,
		secrets,
		nil, /* No Volume Source */
		nil, /* No topology requirements */
		volumeContext,
	)
	if err != nil {
		log.Errorf("Failed to create ephemeral volume %s with size %d, err: %s", volumeName, sizeInBytes, err.Error())
		return nil, status.Error(codes.AlreadyExists,
			fmt.Sprintf("Failed to create ephemeral volume %s with size %d, err: %s", volumeName, sizeInBytes, err.Error()))
	}
	log.Infof("Successfully created ephemeral volume %s with id %s and size %d", volumeName, csiVolume.VolumeId, sizeInBytes)

	// Store ephemeral data for the newly created volume in the staging path
	ephemeralData := Ephemeral{
		VolumeHandle: volumeHandle,
		VolumeID:     csiVolume.VolumeId,
		PodData:      podData,
		SecretRef:    secretRef,
	}

	// persist ephemeral data
	if err := writeData(stagingTargetPath, ephemeralDataFileName, ephemeralData); err != nil {
		return nil, status.Error(codes.Internal,
			fmt.Sprintf("failed to save ephemeral data: %v", err.Error()))
	}
	log.Tracef("Ephemeral data file [%s/%s] created successfully", stagingTargetPath, ephemeralDataFileName)

	// Get Volume using secrets
	volume, err := driver.GetVolumeByID(csiVolume.VolumeId, secrets)
	if err != nil {
		log.Errorf("Failed to get volume %s with id %s, err: %s", volumeName, csiVolume.VolumeId, err.Error())
		return nil, err
	}
	// Update DB entry
	if err := driver.UpdateDB(dbKey, volume); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return volume, nil
}

// NodeUnpublishVolume ...
//
// A Node Plugin MUST implement this RPC call. This RPC is a reverse operation of NodePublishVolume. This RPC MUST undo the work by the
// corresponding NodePublishVolume. This RPC SHALL be called by the CO at least once for each target_path that was successfully setup via
// NodePublishVolume. If the corresponding Controller Plugin has PUBLISH_UNPUBLISH_VOLUME controller capability, the CO SHOULD issue all
// NodeUnpublishVolume (as specified above) before calling ControllerUnpublishVolume for the given node and the given volume. The Plugin
// SHALL assume that this RPC will be executed on the node where the volume is being used.
//
// This RPC is typically called by the CO when the workload using the volume is being moved to a different node, or all the workload using
// the volume on a node has finished.
//
// This operation MUST be idempotent. If this RPC failed, or the CO does not know if it failed or not, it can choose to call NodeUnpublishVolume
// again.
//
//nolint:revive
func (driver *Driver) NodeUnpublishVolume(ctx context.Context, request *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	log.Tracef(">>>>> NodeUnpublishVolume, VolumeId: %s, TargetPath: %s", request.VolumeId, request.TargetPath)
	defer log.Tracef("<<<<< NodeUnpublishVolume, VolumeId: %s, TargetPath: %s", request.VolumeId, request.TargetPath)

	if request.VolumeId == "" {
		return nil, status.Error(codes.InvalidArgument, "Invalid volume ID specified for NodeUnpublishVolume")
	}

	if request.TargetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "Invalid target path specified for NodeUnpublishVolume")
	}

	// Check for duplicate request. If yes, then return ABORTED
	key := fmt.Sprintf("%s:%s:%s", "NodeUnpublishVolume", request.VolumeId, request.TargetPath)
	if err := driver.HandleDuplicateRequest(key); err != nil {
		return nil, err // ABORTED
	}
	defer driver.ClearRequest(key)

	// Check if path exists
	exists, _, _ := util.FileExists(request.TargetPath)
	if exists {
		ephemeral, err := driver.isEphemeralTargetPath(request.TargetPath)
		if err != nil {
			return nil, err
		}
		if ephemeral {
			if err := driver.nodeUnpublishEphemeralVolume(request.VolumeId, request.TargetPath); err != nil {
				log.Errorf("Failed to node unpublish ephemeral volume %s, err: %s", request.VolumeId, err.Error())
				return nil, err
			}
		} else {
			if err := driver.nodeUnpublishVolume(request.TargetPath); err != nil {
				log.Errorf("Failed to node unpublish volume %s, err: %s", request.VolumeId, err.Error())
				return nil, err
			}
		}
	}
	log.Infof("Successfully node unpublished volume %s from targetPath %s", request.VolumeId, request.TargetPath)
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

// Return true, if device file exists in the targetPath's parent directory, else returns false
func (driver *Driver) isEphemeralTargetPath(targetPath string) (bool, error) {
	// Check if the volume is ephemeral (If device file exists in the target path's parent directory).
	// 1) Extract the parent directory path from targetPath (Staged device file directory)
	// 2) Check if the device file 'deviceInfo.json' exists in the directory.
	devFileDir := filepath.Dir(targetPath)
	devFilePath := path.Join(devFileDir, deviceInfoFileName)
	exists, _, err := util.FileExists(devFilePath)
	if err != nil {
		return false, fmt.Errorf("Failed to check if device info file %s exists, %v", devFilePath, err.Error())
	}
	if exists {
		// Ephemeral volume
		log.Tracef("Found [%s]. This is ephemeral target path", devFilePath)
		return true, nil
	}

	// Another way to check if it is ephemeral.
	// Check if 'ephemeral_data.json' exists
	ephemeralDataFilePath := path.Join(devFileDir, ephemeralDataFileName)
	exists, _, err = util.FileExists(ephemeralDataFilePath)
	if err != nil {
		return false, fmt.Errorf("Failed to check if ephemeral data file %s exists, %v", devFilePath, err.Error())
	}
	if exists {
		// Ephemeral volume
		log.Tracef("Found [%s]. This is ephemeral target path", ephemeralDataFilePath)
		return true, nil
	}

	// Another way to check if it is ephemeral.
	// Check if 'vol_data.json' contains ["driverMode" : "ephemeral"]
	volData, err := loadVolumeData(devFileDir, volDataFileName)
	if err != nil {
		return false, err
	}
	if volData[driverModeKey] == ephemeralVolumeMode || volData[volumeLifecycleModeKey] == ephemeralVolumeMode {
		// Ephemeral volume
		log.Tracef("Found driverMode or volumeLifecycleMode as 'ephemeral' in [%s]. This is ephemeral target path", volDataFileName)
		return true, nil
	}

	return false, nil
}

func (driver *Driver) nodeUnpublishVolume(targetPath string) error {
	log.Tracef(">>>>> nodeUnpublishVolume, targetPath: %s", targetPath)
	defer log.Trace("<<<<< nodeUnpublishVolume")

	// Block volume: Check for symlink and remove it
	_, blockDevice, _ := util.IsFileBlockDevice(targetPath)
	if blockDevice {
		// Remove the block device
		log.Tracef("Removing the block device from mpath device %s", targetPath)
		if err := util.FileDelete(targetPath); err != nil {
			return status.Error(codes.Internal,
				fmt.Sprintf("Error removing the block device target path%s, err: %s",
					targetPath, err.Error()))
		}
		return nil
	}

	// Else Mount volume: Unmount the filesystem
	log.Trace("Unmounting filesystem from target path " + targetPath)
	err := driver.chapiDriver.BindUnmount(targetPath)
	if err != nil {
		return status.Error(codes.Internal,
			fmt.Sprintf("Error unmounting target path %s, err: %s", targetPath, err.Error()))
	}
	return nil
}

func (driver *Driver) nodeUnpublishEphemeralVolume(volumeHandle string, targetPath string) error {
	log.Tracef(">>>>> nodeUnpublishEphemeralVolume, volumeHandle: %s, targetPath: %s", volumeHandle, targetPath)
	defer log.Trace("<<<<< nodeUnpublishEphemeralVolume")

	// serialize ephemeral NodeUnpublish() requests
	ephemeralUnpublishLock.Lock()
	defer ephemeralUnpublishLock.Unlock()

	// For ephemeral inline volume, we do the following in-order:
	// 1) Node unpublish (unmount)
	// 2) Node unstage (Remove device and staging device info)
	// 3) Controller unpublish (Remove ACL)
	// 4) Destroy volume

	// 1) Node Unpublish volume (unmount)
	if err := driver.nodeUnpublishVolume(targetPath); err != nil {
		log.Errorf("err: %s", err.Error())
		return err
	}
	log.Infof("Node unpublished ephemeral volume %s from targetPath %s", volumeHandle, targetPath)

	// For ephemeral volume, targetPath's parent directory will be used as 'stagingTargetPath'
	// The device info file is available in this directory.
	stagingTargetPath := filepath.Dir(targetPath)

	// 2) Node Unstage volume (remove device, staging unmount and delete device file)
	if err := driver.nodeUnstageVolume(volumeHandle, stagingTargetPath); err != nil {
		log.Errorf("Error node unstaging the ephemeral volume %s, err: %s", volumeHandle, err.Error())
		return err
	}
	log.Infof("Unstaged the ephemeral volume %s from stagingTargetPath %s",
		volumeHandle, stagingTargetPath)

	// Fetch the volume from the backend using data from ephemeral_data.json file

	// Load Ephemeral data
	ephemeralData, err := loadEphemeralData(stagingTargetPath, ephemeralDataFileName)
	if err != nil {
		log.Errorf("Failed to load ephemeral data from %s, %s", ephemeralDataFileName, err.Error())
		return status.Error(codes.Internal, err.Error())
	}
	if ephemeralData == nil {
		log.Infof("Ephemeral data not found for volume %s, return success", volumeHandle)
		return nil
	}

	// Fetch volume from backend
	// Fetch credentials from secret reference
	log.Tracef("Fetching credentials from ephemeral data %v", ephemeralData)
	if ephemeralData.SecretRef == nil {
		return status.Error(codes.Internal,
			fmt.Sprintf("Missing Secret reference in the ephemeral data %v. Unable to fetch credentials for ephemeral volume %s with ID %s",
				ephemeralData, ephemeralData.VolumeHandle, ephemeralData.VolumeID))
	}
	secrets, err := driver.flavor.GetCredentialsFromSecret(ephemeralData.SecretRef.Name, ephemeralData.SecretRef.Namespace)
	if err != nil {
		log.Error("err: ", err.Error())
		return status.Error(codes.Unavailable,
			fmt.Sprintf("Failed to fetch credentials from secret %s/%s for ephemeral volume %s, err: %s",
				ephemeralData.SecretRef.Name, ephemeralData.SecretRef.Namespace, ephemeralData.VolumeHandle, err.Error()))
	}
	// Get storage provider using secrets
	storageProvider, err := driver.GetStorageProvider(secrets)
	if err != nil {
		log.Error("err: ", err.Error())
		return status.Error(codes.Unavailable,
			fmt.Sprintf("Failed to get storage provider from secrets for volume %s with id %s, err: %s",
				ephemeralData.VolumeHandle, ephemeralData.VolumeID, err.Error()))
	}
	// Fetch the volume from the backend using volume ID
	volume, err := storageProvider.GetVolume(ephemeralData.VolumeID)
	if err != nil {
		log.Error("err: ", err.Error())
		return status.Error(codes.Internal,
			fmt.Sprintf("Error while retrieving ephemeral volume %s with id %s from the backend, err: %s",
				ephemeralData.VolumeHandle, ephemeralData.VolumeID, err.Error()))
	}
	if volume == nil {
		// If volume is not found, then return success and skip both ControllerUnpublish() and DeleteVolume()
		log.Infof("Ephemeral volume %s with ID %s not found on the backend, return success",
			ephemeralData.VolumeHandle, ephemeralData.VolumeID)
		// Remove ephemeral data file as volume does not exists anymore
		removeDataFile(stagingTargetPath, ephemeralDataFileName)
		return nil
	}

	// 3) Controller Unpublish Volume
	// Get Node Info
	nodeID, err := driver.nodeGetInfo()
	if err != nil {
		log.Tracef("Failed to get node info, err: %s", err.Error())
		return status.Error(codes.Internal,
			fmt.Sprintf("Failed to node unpublish ephemeral volume %s, err: %s",
				volumeHandle, err.Error()))
	}
	// Controller Unpublish
	if err := driver.controllerUnpublishVolume(volume.ID, nodeID, secrets); err != nil {
		log.Error("err: ", err.Error())
		return err
	}
	log.Infof("Controller unpublished the ephemeral volume %s with ID %s from nodeID %s",
		volumeHandle, volume.ID, nodeID)

	// 4) Delete Volume
	// Destroy the volume from the backend.
	log.Tracef("Destroying ephemeral volume %s with ID %s", volumeHandle, volume.ID)
	err = storageProvider.DeleteVolume(volume.ID, true /* Force Destroy */)
	if err != nil {
		log.Error("err: ", err.Error())
		return status.Error(codes.Internal,
			fmt.Sprintf(" %s with ID %s from the backend, err: %s",
				volumeHandle, volume.ID, err.Error()))
	}
	log.Infof("Destroyed the ephemeral volume %s with ID %s", volumeHandle, volume.ID)

	// Remove ephemeral data file as volume does not exists anymore
	removeDataFile(stagingTargetPath, ephemeralDataFileName)

	// Delete DB entry
	if err := driver.RemoveFromDB(volume.Name); err != nil {
		return err
	}

	log.Infof("Successfully node unpublished the ephemeral volume %s from targetPath %s", volumeHandle, targetPath)
	return nil
}

// NodeGetVolumeStats ...
//
// A Node plugin MUST implement this RPC call if it has GET_VOLUME_STATS node capability. NodeGetVolumeStats RPC call returns the volume
// capacity statistics available for the volume.
//
// If the volume is being used in BlockVolume mode then used and available MAY be omitted from usage field of NodeGetVolumeStatsResponse.
// Similarly, inode information MAY be omitted from NodeGetVolumeStatsResponse when unavailable.
//
//nolint:revive
func (driver *Driver) NodeGetVolumeStats(ctx context.Context, in *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {
	log.Trace(">>>>> NodeGetVolumeStats")
	defer log.Trace("<<<<< NodeGetVolumeStats")

	if len(in.VolumeId) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodeGetVolumeStats volume ID was empty")
	}
	if len(in.VolumePath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodeGetVolumeStats volume path was empty")
	}

	volumeID := in.GetVolumeId()
	if volumeID == "" {
		return nil, status.Errorf(codes.InvalidArgument, "NodeGetVolumeStats volume ID not found")
	}

	volumePath := in.GetVolumePath()
	if volumePath == "" {
		return nil, status.Errorf(codes.InvalidArgument, "volume path is empty")
	}

	_, err := os.Lstat(in.VolumePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, status.Errorf(codes.NotFound, "path %s does not exist", in.VolumePath)
		}
		return nil, status.Errorf(codes.Internal, "unknown error when stat on %s: %v", in.VolumePath, err)
	}

	isBlock, err := driver.chapiDriver.IsBlockDevice(in.VolumePath)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to determine whether %s is block device: %v", in.VolumePath, err)
	}

	// if block device
	if isBlock {
		bcap, err := driver.chapiDriver.GetBlockSizeBytes(in.VolumePath)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to get block capacity on path %s: %v", in.VolumePath, err)
		}
		return &csi.NodeGetVolumeStatsResponse{
			Usage: []*csi.VolumeUsage{
				{
					Unit:  csi.VolumeUsage_BYTES,
					Total: bcap,
				},
			},
		}, nil
	}

	// if it is filesystem backed device
	metricsProvider := volume.NewMetricsStatFS(in.VolumePath)

	metrics, err := metricsProvider.GetMetrics()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get fs info on path %s: %v", in.VolumePath, err)
	}

	return &csi.NodeGetVolumeStatsResponse{
		Usage: []*csi.VolumeUsage{
			{
				Unit:      csi.VolumeUsage_BYTES,
				Available: metrics.Available.AsDec().UnscaledBig().Int64(),
				Total:     metrics.Capacity.AsDec().UnscaledBig().Int64(),
				Used:      metrics.Used.AsDec().UnscaledBig().Int64(),
			},
			{
				Unit:      csi.VolumeUsage_INODES,
				Available: metrics.InodesFree.AsDec().UnscaledBig().Int64(),
				Total:     metrics.Inodes.AsDec().UnscaledBig().Int64(),
				Used:      metrics.InodesUsed.AsDec().UnscaledBig().Int64(),
			},
		},
	}, nil
}

// NodeExpandVolume ...
//
// A Node Plugin MUST implement this RPC call if it has EXPAND_VOLUME node capability. This RPC call allows CO to expand volume on a node.
//
// NodeExpandVolume ONLY supports expansion of already node-published or node-staged volumes on the given volume_path.
//
// If plugin has STAGE_UNSTAGE_VOLUME node capability then:
//   - NodeExpandVolume MUST be called after successful NodeStageVolume.
//   - NodeExpandVolume MAY be called before or after NodePublishVolume.
//
// Otherwise NodeExpandVolume MUST be called after successful NodePublishVolume.
// Handles both filesystem type device and raw block device
// TODO assuming expand to underlying device size irrespective of provided capacity range. Need to add support of FS resize to fixed capacity eventhough underlying device is much bigger.
//
//nolint:revive
func (driver *Driver) NodeExpandVolume(ctx context.Context, request *csi.NodeExpandVolumeRequest) (*csi.NodeExpandVolumeResponse, error) {
	log.Trace(">>>>> NodeExpandVolume for volume path", request.GetVolumePath())
	defer log.Trace("<<<<< NodeExpandVolume")

	if request.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume ID must be provided for NodeExpandVolume")
	}

	if request.GetVolumePath() == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume path must be provided for NodeExpandVolume")
	}

	// Check for duplicate request. If yes, then return ABORTED
	key := fmt.Sprintf("%s:%s:%s", "NodeExpandVolume", request.VolumeId, request.VolumePath)
	if err := driver.HandleDuplicateRequest(key); err != nil {
		return nil, err // ABORTED
	}
	defer driver.ClearRequest(key)

	//Check if it is a NFS client pod
	log.Tracef("Checking whether the pod is a NFS resource")
	pv, err := driver.flavor.GetVolumeById(request.VolumeId)
	if err != nil {
		log.Errorf("Error occured while getting the persistent volume: %s", err.Error())
		return nil, status.Error(codes.Internal, fmt.Sprintf("Cannot find the volume for the volume ID: %s, Error : %s", request.VolumeId, err.Error()))
	} else {
		if driver.IsNFSResourceRequest(pv.Spec.CSI.VolumeAttributes) {
			log.Infof("NodeExpandVolume requested with NFS resources, returning success")
			return &csi.NodeExpandVolumeResponse{}, nil
		}
	}

	accessType := model.MountType
	// Derive the accessProtocol from volume attributes of PV
	accessProtocol := ""
	if pv != nil && pv.Spec.CSI != nil && pv.Spec.CSI.VolumeAttributes != nil {
		accessProtocol = pv.Spec.CSI.VolumeAttributes[accessProtocolKey]
		log.Tracef("Volume attributes found in the persistent volume for volume ID: %s with accessProtocol %s", request.VolumeId, accessProtocol)
	} else {
		log.Warnf("Volume attributes not found in the persistent volume for volume ID: %s defaulting to iSCSI protocol", request.VolumeId)
		accessProtocol = iscsi
	}

	// VolumeCapability is only available from CSI spec v1.2
	if request.GetVolumeCapability() != nil {
		switch request.GetVolumeCapability().GetAccessType().(type) {
		case *csi.VolumeCapability_Block:
			accessType = model.BlockType
		}
	} else if strings.HasPrefix(request.GetVolumePath(), "/dev/") {
		// for raw block device volume-path is device path: i.e /dev/dm-1
		accessType = model.BlockType
	}

	var expandErr error
	targetPath := ""
	if accessType == model.BlockType {
		// For block volumes, the volume path is the Kubernetes publish path (e.g., /var/lib/kubelet/plugins/.../volumeDevices/publish/...)
		// which is a block device file created with mknod, not the actual multipath device.
		// We must read the staging device info to get the real device path (e.g., /dev/mapper/mpathX)
		stagingPath := request.GetStagingTargetPath()
		if stagingPath == "" {
		// staging_target_path is OPTIONAL in the CSI NodeExpandVolume spec, and kubelet's 
		// block-volume expand path leaves it empty (it's only threaded through for filesystem 
		// resize). When empty, derive the node-local staging path from the per-pod publish 
		// path — both live under the same kubelet volumeDevices directory:
		//  //   publish: .../volumeDevices/publish/<pvName>/<podUID> 
		// //    staging: .../volumeDevices/staging/<pvName>/
			stagingPath = strings.Replace(filepath.Dir(request.GetVolumePath()), "/publish/", "/staging/", 1)
			log.Infof("staging_target_path not provided (RWX block volume), derived staging path: %s", stagingPath)
		}
		stagedDevice, err := readStagedDeviceInfo(stagingPath)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument,
				fmt.Sprintf("Cannot get staging device info for block volume expansion from staging path %s, Error: %s",
					stagingPath, err.Error()))
		}
		if stagedDevice == nil || stagedDevice.Device == nil {
			return nil, status.Error(codes.Internal,
				fmt.Sprintf("Invalid staging device info found for block volume expansion. Staging device cannot be nil"))
		}

		// Use the actual device path from staging (e.g., /dev/mapper/mpathX)
		targetPath = stagedDevice.Device.AltFullPathName
		log.Infof("About to expand block device %s (resolved from staging path %s, volume path %s) to underlying volume size",
			targetPath, stagingPath, request.VolumePath)
		expandErr = driver.chapiDriver.ExpandDevice(targetPath, model.BlockType, accessProtocol)
	} else {
		// figure out if volumePath is actually a staging path
		stagedDevice, err := readStagedDeviceInfo(request.GetVolumePath())
		if err != nil {
			// See if the "staging_target_path contains the deviceInfo.json
			// This behaviour is peculiar to only k8s 1.19
			stagedDevice, err = readStagedDeviceInfo(request.GetStagingTargetPath())
			if err != nil {
				return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("Cannot get staging device info from volume path %s, staged location %s, Error : %s", request.GetVolumePath(), request.GetStagingTargetPath(), err.Error()))
			}
		}
		if stagedDevice == nil || stagedDevice.Device == nil {
			return nil, status.Error(codes.Internal,
				fmt.Sprintf("Invalid staging device info found in the path %s. Staging device cannot be nil",
					request.GetVolumePath()))
		}
		if stagedDevice.MountInfo == nil {
			return nil, status.Error(codes.Internal,
				fmt.Sprintf("Missing mount info in the staging device %v. Mount info cannot be nil",
					stagedDevice))
		}
		// Mount point
		targetPath = stagedDevice.MountInfo.MountPoint
		// Expand device to underlying volume size
		log.Infof("About to expand device %s with access type mount to underlying volume size",
			request.VolumePath)
		expandErr = driver.chapiDriver.ExpandDevice(targetPath, model.MountType, accessProtocol)
	}

	if expandErr != nil {
		return nil, status.Error(codes.Internal,
			fmt.Sprintf("Unable to expand device, %s", expandErr.Error()))
	}
	// no need to report device capacity here
	return &csi.NodeExpandVolumeResponse{}, nil
}

// NodeGetInfo ...
//
// A Node Plugin MUST implement this RPC call if the plugin has PUBLISH_UNPUBLISH_VOLUME controller capability. The Plugin SHALL assume that
// this RPC will be executed on the node where the volume will be used. The CO SHOULD call this RPC for the node at which it wants to place
// the workload. The CO MAY call this RPC more than once for a given node. The SP SHALL NOT expect the CO to call this RPC more than once. The
// result of this call will be used by CO in ControllerPublishVolume.
//
//nolint:revive
func (driver *Driver) NodeGetInfo(ctx context.Context, req *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	log.Trace(">>>>> NodeGetInfo")
	defer log.Trace("<<<<< NodeGetInfo")

	nodeID, err := driver.nodeGetInfo()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	// Decode and check if the node is configured
	nodeInfo, err := driver.flavor.GetNodeInfo(nodeID)
	if err != nil {
		log.Error("Cannot unmarshal node from node ID. err: ", err.Error())
		return nil, status.Error(codes.NotFound, err.Error())
	}

	nodeLabels, err := driver.flavor.GetNodeLabelsByName(nodeInfo.Name)
	log.Infof("node %s nodeLabels: %+v", nodeInfo.Name, nodeLabels)
	if err != nil {
		log.Error("Cannot load node labels from node. err: ", err.Error())
		return nil, status.Error(codes.NotFound, err.Error())
	}

	accessableTopologySegments := make(map[string]string)

	for key, value := range nodeLabels {
		log.Tracef("node %s label: %s => %s", nodeInfo.Name, key, value)
		if key == defaultCSITopologyKey {
			log.Infof("FOUND node %s label: %s => %s", nodeInfo.Name, key, value)
			accessableTopologySegments[key] = value
		}
	}

	topo := &csi.Topology{Segments: accessableTopologySegments}

	log.Infof("node %s topo: %+v", nodeInfo.Name, topo)
	// Get max volume per node from environment variable
	nodeMaxVolumesLimit := driver.nodeGetIntEnv(maxVolumesPerNodeKey)

	// Maximum number of volumes that controller can publish to the node.
	// If value is not set or zero CO SHALL decide how many volumes of
	// this type can be published by the controller to the node. The
	// plugin MUST NOT set negative values here.
	// This field is OPTIONAL.
	if nodeMaxVolumesLimit <= 0 {
		nodeMaxVolumesLimit = defaultMaxVolPerNode
	}

	// Enable watcher only once. GetNodeInfo rpc may be called multiple times by external
	// provisioner.
	if !isWatcherEnabled {
		// Create a anonymous wrapper function over nodeGetInfo. This is os event driven
		// fn execution.
		getNodeInfoFunc := func() {
			nodeID, err := driver.nodeGetInfo()
			if err != nil {
				log.Errorf("Failed to update %s nodeInfo. Error: %s", nodeID, err.Error())
			}
			return
		}
		// Register anonymous wrapper function(watcher).
		watcher, _ := util.InitializeWatcher(getNodeInfoFunc)
		// Add list of files /and directories to watch. The list contains
		// iSCSI , FC and CHAP Info and Networking config directories
		list := []string{"/etc/sysconfig/network-scripts/", "/etc/sysconfig/network/", "/etc/iscsi/initiatorname.iscsi", "/etc/networks", "/etc/iscsi/iscsid.conf", "/etc/nvme/hostnqn"}
		watcher.AddWatchList(list)
		// Start event the watcher in a separate thread.
		go watcher.StartWatcher()
		isWatcherEnabled = true
	}

	return &csi.NodeGetInfoResponse{
		NodeId:             nodeID,
		AccessibleTopology: topo,
		MaxVolumesPerNode:  nodeMaxVolumesLimit,
	}, nil
}

// Get cluster node environment variable, convert it to int64
func (driver *Driver) nodeGetIntEnv(envKey string) int64 {
	// Read max_volume_per_node from env
	envVal := os.Getenv(envKey)
	// Check if env variable is set by user
	if envVal == "" {
		return 0
	}
	val, err := strconv.ParseInt(envVal, 10, 64)
	if err != nil {
		log.Warnf("Failed to read cluster node %s setting. Error: %s", envKey, err.Error())
		return 0
	}
	return val
}

// nolint: gocyclo
func (driver *Driver) nodeGetInfo() (string, error) {
	hosts, err := driver.chapiDriver.GetHosts()
	if err != nil {
		return "", errors.New("Failed to get host from chapi driver")
	}
	host := (*hosts)[0]

	hostNameAndDomain, err := driver.chapiDriver.GetHostNameAndDomain()
	if err != nil {
		log.Error("Failed to get host name and domain")
		return "", errors.New("Failed to get host name and domain host")
	}
	log.Infof("Host name reported as %s", hostNameAndDomain[0])

	hostname := hostNameAndDomain[0]
	if disableHostname, _ := strconv.ParseBool(os.Getenv(flavor.DisableHostnameEnvKey)); disableHostname {
		fqdn := hostNameAndDomain[0]
		if hostNameAndDomain[1] != "" {
			fqdn = hostNameAndDomain[0] + "." + hostNameAndDomain[1]
		}
		maxLen := int(driver.nodeGetIntEnv(flavor.MaxHostnameLenEnvKey))
		if maxLen <= 0 {
			maxLen = flavor.DefaultMaxHostnameLen
		}
		sanitized := flavor.SanitizeHostname(fqdn, host.UUID, maxLen)
		log.Infof("Hostname sanitization enabled, registering %q as %q", hostname, sanitized)
		hostname = sanitized
	}

	initiators, err := driver.chapiDriver.GetHostInitiators()
	if err != nil {
		log.Errorf("Failed to get initiators for host %s.  Error: %s", hostNameAndDomain[0], err.Error())
		return "", errors.New("Failed to get initiators for host")
	}

	networks, err := driver.chapiDriver.GetHostNetworks()
	if err != nil {
		log.Errorf("Failed to get networks for host %s.  Error: %s", hostNameAndDomain[0], err.Error())
		return "", errors.New("Failed to get networks for host")
	}

	var iqns []*string
	var wwpns []*string
	var nqns []*string
	for _, initiator := range initiators {
		if initiator.Type == iscsi {
			for i := 0; i < len(initiator.Init); i++ {
				iqns = append(iqns, &initiator.Init[i])
			}
		} else if initiator.Type == nvmeotcp {
			for i := 0; i < len(initiator.Init); i++ {
				nqns = append(nqns, &initiator.Init[i])
			}
		} else {
			for i := 0; i < len(initiator.Init); i++ {
				wwpns = append(wwpns, &initiator.Init[i])
			}
		}
	}
	var cidrNetworks []*string
	for _, network := range networks {
		log.Infof("Processing network named %s with IpV4 CIDR %s", network.Name, network.CidrNetwork)
		if network.CidrNetwork != "" {
			cidrNetwork := network.CidrNetwork
			cidrNetworks = append(cidrNetworks, &cidrNetwork)
		}
	}

	node := &model.Node{
		Name:     hostname,
		UUID:     host.UUID,
		Iqns:     iqns,
		Networks: cidrNetworks,
		Wwpns:    wwpns,
		Nqns:     nqns,
	}

	nodeID, err := driver.flavor.LoadNodeInfo(node)
	if err != nil {
		return "", status.Error(codes.Internal, "Failed to load node info")
	}

	return nodeID, nil

	// NOTE...
	// No secrets are provided to NodeGetInfo.  Therefore, we cannot connect to a CSP here in order to tell it about
	// this node prior to any possible publish request.  We must wait for ControllerPublishVolume to notify the CSP
}

// NodeGetCapabilities ...
//
// A Node Plugin MUST implement this RPC call. This RPC allows the CO to check the supported capabilities of node service provided by the
// Plugin.
//
//nolint:revive
func (driver *Driver) NodeGetCapabilities(ctx context.Context, req *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	log.Trace(">>>>> NodeGetCapabilities")
	defer log.Trace("<<<<< NodeGetCapabilities")

	return &csi.NodeGetCapabilitiesResponse{
		Capabilities: driver.nodeServiceCapabilities,
	}, nil
}

func readStagedDeviceInfo(targetPath string) (*StagingDevice, error) {
	log.Trace(">>>>> readStagedDeviceInfo, targetPath: ", targetPath)
	defer log.Trace("<<<<< readStagedDeviceInfo")

	filePath := path.Join(targetPath, deviceInfoFileName)

	// Check if the file exists
	exists, _, err := util.FileExists(filePath)
	if err != nil {
		return nil, fmt.Errorf("Failed to check if device info file %s exists, %v", filePath, err.Error())
	}
	if !exists {
		return nil, fmt.Errorf("Device info file %s does not exist", filePath)
	}

	// Read from file
	deviceInfo, err := ioutil.ReadFile(filePath)
	if err != nil {
		log.Errorf("Error reading the device info file %s, err: %s", filePath, err.Error())
		return nil, err
	}

	// Decode into device object
	var stagingDev StagingDevice
	err = json.Unmarshal(deviceInfo, &stagingDev)
	if err != nil {
		log.Error("Error unmarshalling the staged device, err: ", err.Error())
		return nil, err
	}

	return &stagingDev, nil
}

// loadEphemeralData loads ephemeral data from specified json file/location
/* SAMPLE EPHEMERAL DATA FILE CONTENTS: 'ephemeral_data.json'
{
	"secret_ref" : {
		"namespace" : "kube-system",
		"name" : "nimble-secret"
	},
	"pod_data" : {
		"namespace" : "kube-system",
		"uid" : "daa1c178-9666-4afd-85fe-7906e1384c05",
		"name" : "my-pod-inline-mount-test"
	},
	"volume_handle" : "csi-f4f081da0a1ec68b65231cf29fe0d332330eaa136f0284d72c447f49ce665d87",
	"volume_id" : "0601a32bf8f45646a50000000000000000000005fd"
}
*/
func loadEphemeralData(dir string, fileName string) (*Ephemeral, error) {
	dataFilePath := filepath.Join(dir, fileName)
	log.Tracef("loading data file [%s]", dataFilePath)

	// Check if the fileexists
	exists, _, _ := util.FileExists(dataFilePath)
	if !exists {
		log.Infof("Ephemeral data file %s does not exist. Returning here", dataFilePath)
		return nil, nil // Ephemeral volume data not found
	}

	file, err := os.Open(dataFilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open volume data file [%s], %v", dataFilePath, err)
	}
	defer file.Close()
	data := Ephemeral{}
	if err := json.NewDecoder(file).Decode(&data); err != nil {
		return nil, fmt.Errorf("failed to parse data file [%s], %v", dataFilePath, err)
	}
	log.Tracef("Data file [%s] loaded successfully", dataFilePath)
	return &data, nil
}

// loadVolumeData loads volume data from specified json file/location
/* SAMPLE VOLUME DATA FILE CONTENTS: 'vol_data.json'
{
	"volumeHandle" : "csi-f4f081da0a1ec68b65231cf29fe0d332330eaa136f0284d72c447f49ce665d87",
	"driverMode" : "ephemeral",
	"driverName" : "csi.hpe.com",
	"nodeName" : "suneeth-k8s-sjc-2.vlab.nimblestorage.com",
	"specVolID" : "my-volume-1",
	"attachmentID" : "csi-81d5ddd664b04e64b8b5a19a0f266237978584d1478598a8bd970c5e25f88484"
}
*/
func loadVolumeData(dir string, fileName string) (map[string]string, error) {
	dataFilePath := filepath.Join(dir, fileName)
	log.Tracef("loading data file [%s]", dataFilePath)

	// Check if the fileexists
	exists, _, _ := util.FileExists(dataFilePath)
	if !exists {
		log.Infof("Volume data file %s does not exist. Returning here", dataFilePath)
		return nil, nil // Volume data not found
	}

	file, err := os.Open(dataFilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open volume data file [%s], %v", dataFilePath, err)
	}
	defer file.Close()
	data := map[string]string{}
	if err := json.NewDecoder(file).Decode(&data); err != nil {
		return nil, fmt.Errorf("failed to parse data file [%s], %v", dataFilePath, err)
	}
	log.Tracef("Data file [%s] loaded successfully", dataFilePath)
	return data, nil
}
