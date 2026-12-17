/*
Copyright (c) Advanced Micro Devices, Inc. All rights reserved.

Licensed under the Apache License, Version 2.0 (the \"License\");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an \"AS IS\" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package amdgpu is a collection of utility functions to access various properties
// of AMD GPU via Linux kernel interfaces like sysfs.
package amdgpu

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	klog "k8s.io/klog/v2"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/amdsmi"
)

// marketNamesLookup returns AMD SMI market names keyed by lower-case PCI
// address. It is a variable so tests can stub the cgo layer.
var marketNamesLookup = amdsmi.MarketNames

// marketNameCache holds the AMD SMI market names that have actually been
// resolved (lower-case PCI address -> name) for the life of the process: names do
// not change at runtime, and GetAMDGPUs runs on every auto-partition Prepare. A
// GPU absent from the cache is a miss that a later pass retries; an empty or
// partial lookup result is never treated as complete. The logged* sets make the
// per-GPU log lines fire once per process.
var marketNameCache struct {
	mu         sync.Mutex
	names      map[string]string
	loggedInfo map[string]bool
	loggedWarn map[string]bool
}

// resetMarketNameCache clears the process-wide cache; for tests.
func resetMarketNameCache() {
	marketNameCache.mu.Lock()
	defer marketNameCache.mu.Unlock()
	marketNameCache.names = nil
	marketNameCache.loggedInfo = nil
	marketNameCache.loggedWarn = nil
}

// marketNameSource is the per-discovery-pass front of marketNameCache. It
// remembers that a lookup was already attempted in this pass, so a pass does at
// most one AMD SMI lookup however many GPUs miss the cache. Create one per
// GetAMDGPUs call; it is not shared across passes.
type marketNameSource struct {
	attempted bool
	lastErr   error
}

// get returns the AMD SMI market name for pciAddr. A cache hit makes no lookup.
// On a miss it does one lookup per pass and merges any non-empty names into the
// cache; later misses in the same pass are answered without another lookup.
// first reports whether this is the first time this GPU was resolved (or, on
// error, failed to resolve) in this process, for log-once behaviour.
func (m *marketNameSource) get(pciAddr string) (name string, first bool, err error) {
	c := &marketNameCache
	c.mu.Lock()
	defer c.mu.Unlock()
	key := strings.ToLower(pciAddr)
	if n := c.names[key]; n != "" {
		return n, markOnce(&c.loggedInfo, key), nil
	}
	if !m.attempted {
		m.attempted = true
		names, lerr := marketNamesLookup()
		m.lastErr = lerr
		if lerr == nil {
			if c.names == nil {
				c.names = make(map[string]string, len(names))
			}
			for addr, n := range names {
				if n != "" {
					c.names[strings.ToLower(addr)] = n
				}
			}
		}
	}
	if n := c.names[key]; n != "" {
		return n, markOnce(&c.loggedInfo, key), nil
	}
	err = m.lastErr
	if err == nil {
		err = fmt.Errorf("AMD SMI reported no market name for %s", pciAddr)
	}
	return "", markOnce(&c.loggedWarn, key), err
}

// markOnce records key in set and reports whether it was newly added.
func markOnce(set *map[string]bool, key string) bool {
	if *set == nil {
		*set = make(map[string]bool)
	}
	if (*set)[key] {
		return false
	}
	(*set)[key] = true
	return true
}

// normalizeProductName trims the name and rewrites it into the attribute form
// (spaces and slashes to underscores, parentheses dropped). It mirrors the AMD
// node labeller's "product-name" normalisation so the DRA attribute and the node
// label agree; marketing names can contain a slash, e.g. "AMD Instinct MI250X / MI250".
func normalizeProductName(name string) string {
	replacer := strings.NewReplacer(" ", "_", "(", "", ")", "", "/", "_")
	return replacer.Replace(strings.TrimSpace(name))
}

// resolveProductName returns the normalized product name for a GPU. sysfsName is
// the raw content of the sysfs product_name file and sysfsErr the error from
// reading it (nil when the read succeeded). sysfs is the primary source. Some
// GPUs (e.g. MI350P) expose an empty product_name, so when it is missing or empty
// the AMD SMI market name (cached per process, at most one lookup per pass via
// smi) is used. A warning naming the GPU is logged
// (once per GPU per process) only when both sources fail, in which case "" is
// returned.
func resolveProductName(pciAddr, sysfsName string, sysfsErr error, smi *marketNameSource) string {
	if sysfsErr == nil {
		if name := normalizeProductName(sysfsName); name != "" {
			return name
		}
	}
	reason := "empty"
	if sysfsErr != nil {
		reason = fmt.Sprintf("unreadable (%v)", sysfsErr)
	}
	name, first, err := smi.get(pciAddr)
	if err != nil {
		if first {
			klog.Warningf("Could not determine product name for GPU %s: sysfs product_name is %s and AMD SMI market name lookup failed: %v", pciAddr, reason, err)
		}
		return ""
	}
	if first {
		klog.Infof("sysfs product_name for GPU %s is %s, using AMD SMI market name %q", pciAddr, reason, name)
	}
	return normalizeProductName(name)
}

// GetDriverVersion reads the AMDGPU driver version from the amdgpu kernel
// module. Reading /sys/module/amdgpu/version directly (rather than globbing
// every DRM card's driver) keeps the result specific to amdgpu on mixed-vendor
// nodes, where another vendor's module would otherwise report its own version.
//
// Returns "" when the version is unavailable (e.g. the in-kernel amdgpu module
// does not set a version string) so the caller omits the driverVersion
// attribute entirely rather than publishing a synthetic value.
func GetDriverVersion() string {
	b, err := os.ReadFile("/sys/module/amdgpu/version")
	if err != nil {
		klog.Warningf("Failed to read amdgpu module version: %s; driverVersion attribute will be omitted", err)
		return ""
	}

	driverVersion := strings.TrimSpace(string(b))
	if driverVersion == "" {
		klog.Warningf("amdgpu module reports no version string; driverVersion attribute will be omitted")
	}

	return driverVersion
}

// SemverDriverVersion trims the AMDGPU version to MAJOR.MINOR.PATCH. The
// out-of-tree amdgpu module reports a 4-component string (e.g. "6.19.14.31400000"
// where the trailing field is a build number), which the DRA ResourceSlice
// VersionValue rejects for not being valid semver 2.0.0. Keep the first three
// numeric components and drop the build metadata; the full raw string is
// published separately as a string attribute.
func SemverDriverVersion(version string) string {
	parts := strings.Split(version, ".")
	if len(parts) <= 3 {
		return version
	}
	return strings.Join(parts[:3], ".")
}

// GetAMDGPUs return a map of AMD GPU on a node identified by the part of the pci address
func GetAMDGPUs() map[string]map[string]interface{} {
	if _, err := os.Stat("/sys/module/amdgpu/drivers/"); err != nil {
		klog.Warningf("amdgpu driver unavailable: %s", err)
		return make(map[string]map[string]interface{})
	}

	// One AMD SMI lookup at most for this discovery pass.
	smi := &marketNameSource{}

	//ex: /sys/module/amdgpu/drivers/pci:amdgpu/0000:19:00.0
	matches, _ := filepath.Glob("/sys/module/amdgpu/drivers/pci:amdgpu/[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]:*")

	devID := ""
	devices := make(map[string]map[string]interface{})
	card, renderD, nodeId := 0, 128, 0

	// Get comprehensive topology information once instead of multiple calls
	topologyInfo := GetTopologyInfo()

	// Get driver version once for all devices
	globalDriverVersion := GetDriverVersion()

	for _, path := range matches {
		computePartitionFile := filepath.Join(path, "current_compute_partition")
		memoryPartitionFile := filepath.Join(path, "current_memory_partition")
		numaNodeFile := filepath.Join(path, "numa_node")

		computePartitionType, memoryPartitionType := "", ""
		var numaNode int

		// Only a missing control confirms a non-partitionable GPU. A read
		// failure during reload must not be mistaken for lack of support.
		computeModeMissing := false
		if data, err := os.ReadFile(computePartitionFile); err == nil {
			computePartitionType = strings.ToLower(strings.TrimSpace(string(data)))
		} else {
			computeModeMissing = os.IsNotExist(err)
			klog.Warningf("Failed to read 'current_compute_partition' file at %s: %s", computePartitionFile, err)
		}

		// Read the memory partition
		if data, err := os.ReadFile(memoryPartitionFile); err == nil {
			memoryPartitionType = strings.ToLower(strings.TrimSpace(string(data)))
		} else {
			klog.Warningf("Failed to read 'current_memory_partition' file at %s: %s", memoryPartitionFile, err)
		}

		if data, err := os.ReadFile(numaNodeFile); err == nil {
			numaNodeStr := strings.TrimSpace(string(data))
			numaNode, err = strconv.Atoi(numaNodeStr)
			if err != nil {
				klog.Warningf("Failed to convert 'numa_node' value to int: %s", err)
				continue
			}
		} else {
			klog.Warningf("Failed to read 'numa_node' file at %s: %s", numaNodeFile, err)
			continue
		}

		klog.V(4).Info(path)
		devPaths, _ := filepath.Glob(path + "/drm/*")

		for _, devPath := range devPaths {
			switch name := filepath.Base(devPath); {
			case name[0:4] == "card":
				card, _ = strconv.Atoi(name[4:])
			case name[0:7] == "renderD":
				renderD, _ = strconv.Atoi(name[7:])
				if info, exists := topologyInfo[renderD]; exists {
					devID = info.UniqueID
					nodeId = info.NodeID
				}
			}

		}
		// Extract PCI address from path (e.g., "0000:19:00.0" from "/sys/module/amdgpu/drivers/pci:amdgpu/0000:19:00.0")
		pciAddr := filepath.Base(path)

		// Get product name
		productNamePath := fmt.Sprintf("/sys/class/drm/card%d/device/product_name", card)
		b, readErr := os.ReadFile(productNamePath)
		productName := resolveProductName(pciAddr, string(b), readErr, smi)

		sysfsDeviceID := GetDeviceID(fmt.Sprintf("card%d", card))

		// add devID and topology info so that we can identify later which gpu should get reported under which resource type
		deviceInfo := map[string]interface{}{
			"card":                 card,
			"renderD":              renderD,
			"kfdID":                devID,
			"deviceID":             sysfsDeviceID,
			"pciAddr":              pciAddr,
			"driverVersion":        globalDriverVersion,
			"computePartitionType": computePartitionType,
			"computeModeMissing":   computeModeMissing,
			"memoryPartitionType":  memoryPartitionType,
			"numaNode":             numaNode,
			"nodeId":               nodeId,
			"productName":          productName,
		}

		if computePartitionType != "" {
			if modes, err := os.ReadFile(filepath.Join(path, "available_compute_partition")); err == nil {
				deviceInfo["availableComputePartitions"] = string(modes)
			}
			if modes, err := os.ReadFile(filepath.Join(path, "available_memory_partition")); err == nil {
				deviceInfo["availableMemoryPartitions"] = string(modes)
			}
		}

		// Add SIMD and CU information from topology if available
		if info, exists := topologyInfo[renderD]; exists {
			// Omit the key only for legacy KFD data. An explicit zero tells
			// discovery that the GPU's XCC count cannot be trusted.
			if info.GPUXCCCount > 0 || info.xccIncomplete {
				deviceInfo["numXCC"] = info.GPUXCCCount
			}
			deviceInfo["simdCount"] = info.SimdCount
			deviceInfo["simdPerCU"] = info.SimdPerCU
			deviceInfo["cuCount"] = info.CUCount
			deviceInfo["vramBytes"] = info.VramBytes
			deviceInfo["gfxTarget"] = info.GfxTarget
		}

		devices[filepath.Base(path)] = deviceInfo
	}

	// certain products have additional devices (such as MI300's partitions)
	//ex: /sys/devices/platform/amdgpu_xcp_30
	platformMatches, _ := filepath.Glob("/sys/devices/platform/amdgpu_xcp_*")

	for _, path := range platformMatches {
		klog.V(4).Info(path)
		devPaths, _ := filepath.Glob(path + "/drm/*")

		computePartitionType, memoryPartitionType := "", ""
		numaNode := -1
		parentPciAddr := ""
		productName := ""
		sysfsDeviceID := ""

		for _, devPath := range devPaths {
			switch name := filepath.Base(devPath); {
			case name[0:4] == "card":
				card, _ = strconv.Atoi(name[4:])
			case name[0:7] == "renderD":
				renderD, _ = strconv.Atoi(name[7:])
				if info, exists := topologyInfo[renderD]; exists {
					devID = info.UniqueID
					nodeId = info.NodeID
				}
				// Set the computePartitionType, memoryPartitionType, numaNode, PCI address from the real GPU using the common devID
				for _, device := range devices {
					if device["kfdID"] == devID {
						parentPciAddr = device["pciAddr"].(string)
						numaNode = device["numaNode"].(int)
						productName = device["productName"].(string)
						sysfsDeviceID = device["deviceID"].(string)
						if device["computePartitionType"].(string) != "" && device["memoryPartitionType"].(string) != "" {
							computePartitionType = device["computePartitionType"].(string)
							memoryPartitionType = device["memoryPartitionType"].(string)
							break
						}
					}
				}
			}
		}
		// This is needed because some of the visible renderD are actually not valid
		// Their validity depends on topology information from KFD

		if _, exists := topologyInfo[renderD]; !exists {
			continue
		}
		if numaNode == -1 || parentPciAddr == "" {
			continue
		}

		deviceInfo := map[string]interface{}{
			"card":                 card,
			"renderD":              renderD,
			"kfdID":                devID,
			"deviceID":             sysfsDeviceID,
			"pciAddr":              parentPciAddr,
			"driverVersion":        globalDriverVersion,
			"computePartitionType": computePartitionType,
			"memoryPartitionType":  memoryPartitionType,
			"numaNode":             numaNode,
			"nodeId":               nodeId,
			"productName":          productName,
		}

		// Add SIMD and CU information from topology if available
		if info, exists := topologyInfo[renderD]; exists {
			deviceInfo["simdCount"] = info.SimdCount
			deviceInfo["simdPerCU"] = info.SimdPerCU
			deviceInfo["cuCount"] = info.CUCount
			deviceInfo["vramBytes"] = info.VramBytes
			deviceInfo["gfxTarget"] = info.GfxTarget
		}

		devices[filepath.Base(path)] = deviceInfo
	}
	klog.V(4).Infof("Devices map: %v", devices)
	return devices
}

// GetDeviceID reads the PCI device ID from sysfs for the given DRM card
// Returns the device ID string (e.g., "0x740f") or empty string on failure
func GetDeviceID(cardName string) string {
	sysfsDevicePath := "/sys/class/drm/" + cardName + "/device/device"
	b, err := os.ReadFile(sysfsDevicePath)
	if err != nil {
		klog.Warningf("Failed to read device ID from %s: %s", sysfsDevicePath, err)
		return ""
	}
	return strings.TrimSpace(string(b))
}

// AMDGPU check if a particular card is an AMD GPU by checking the device's vendor ID
func AMDGPU(cardName string) bool {
	sysfsVendorPath := "/sys/class/drm/" + cardName + "/device/vendor"
	b, err := os.ReadFile(sysfsVendorPath)
	if err == nil {
		vid := strings.TrimSpace(string(b))

		// AMD vendor ID is 0x1002
		if vid == "0x1002" {
			return true
		}
	} else {
		klog.Errorf("Error opening %s: %s", sysfsVendorPath, err)
	}
	return false
}

var errTopologyPropertyMissing = errors.New("topology property not found")

// ParseTopologyProperties parse for a property value in kfd topology file
// The format is usually one entry per line <name> <value>.  Examples in
// testdata/topology-parsing/.
func ParseTopologyProperties(path string, re *regexp.Regexp) (int64, error) {
	f, e := os.Open(path)
	if e != nil {
		return 0, e
	}

	e = fmt.Errorf("%w: %s", errTopologyPropertyMissing, re)
	v := int64(0)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		m := re.FindStringSubmatch(scanner.Text())
		if m == nil {
			continue
		}

		v, e = strconv.ParseInt(m[1], 0, 64)
		break
	}
	scanErr := scanner.Err()
	closeErr := f.Close()
	if scanErr != nil {
		return 0, scanErr
	}
	if e == nil && closeErr != nil {
		return 0, closeErr
	}

	return v, e
}

// ParseTopologyProperties parse for a property value in kfd topology file as string
// The format is usually one entry per line <name> <value>.  Examples in
// testdata/topology-parsing/.
func ParseTopologyPropertiesString(path string, re *regexp.Regexp) (string, error) {
	f, e := os.Open(path)
	if e != nil {
		return "", e
	}

	e = errors.New("Topology property not found.  Regex: " + re.String())
	v := ""
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		m := re.FindStringSubmatch(scanner.Text())
		if m == nil {
			continue
		}

		v = m[1]
		e = nil
		break
	}
	scanErr := scanner.Err()
	closeErr := f.Close()
	if scanErr != nil {
		return "", scanErr
	}
	if e == nil && closeErr != nil {
		return "", closeErr
	}

	return v, e
}

// TopologyInfo holds topology information for a render device
type TopologyInfo struct {
	RenderDeviceID int    // The render device ID (e.g., 134 for renderD134)
	UniqueID       string // Unique ID from topology
	NodeID         int    // KFD node ID
	SimdCount      int    // Number of SIMD units
	SimdPerCU      int    // SIMD units per compute unit
	CUCount        int    // Computed: SimdCount / SimdPerCU
	VramBytes      uint64 // VRAM size in bytes
	GPUXCCCount    int    // Total XCCs across all KFD nodes of this physical GPU
	xccIncomplete  bool   // Missing on some siblings, invalid, or unreadable
	GfxTarget      string // LLVM target name (e.g., "gfx942"); empty when KFD reports none
}

// GfxTargetName converts KFD's gfx_target_version (major*10000 + minor*100 +
// stepping) to the LLVM target name ROCm uses, with minor and stepping in hex
// (90010 is gfx90a). It returns "" for 0, which KFD reports for CPU nodes.
// Like ROCm's runtime, it names gfx1250's ASIC revision 0 (A0) gfx1250-strict,
// the one target with a strict variant.
func GfxTargetName(version, asicRevision int64) string {
	if version <= 0 {
		return ""
	}
	name := fmt.Sprintf("gfx%d%x%x", version/10000, version/100%100, version%100)
	if version == 120500 && asicRevision == 0 {
		name += "-strict"
	}
	return name
}

var topoDrmRenderMinorRe = regexp.MustCompile(`drm_render_minor\s(\d+)`)
var topoGfxTargetVersionRe = regexp.MustCompile(`gfx_target_version\s(\d+)`)
var topoCapabilityRe = regexp.MustCompile(`capability\s(\d+)`)
var topoNumXCCRe = regexp.MustCompile(`^num_xcc\b\s*(.*)$`)
var topoSimdCountRe = regexp.MustCompile(`simd_count\s(\d+)`)
var topoSimdPerCuRe = regexp.MustCompile(`simd_per_cu\s(\d+)`)
var topoSizeInBytesRe = regexp.MustCompile(`size_in_bytes\s(\d+)`)
var topoLocationIdRe = regexp.MustCompile(`location_id\s(\d+)`)
var topoDomainRe = regexp.MustCompile(`domain\s(\d+)`)

// GetTopologyInfo returns comprehensive topology information for all render devices
// This combines the functionality of GetDevIdsFromTopology and GetNodeIdsFromTopology
func GetTopologyInfo(topoRootParam ...string) map[int]*TopologyInfo {
	topoRoot := "/sys/class/kfd/kfd"
	if len(topoRootParam) == 1 {
		topoRoot = topoRootParam[0]
	}

	topologyInfoMap := make(map[int]*TopologyInfo)
	type xccTotal struct {
		count            int
		missing, invalid bool
	}
	xccByGPU := make(map[string]xccTotal)
	var nodeFiles []string
	var err error

	if nodeFiles, err = filepath.Glob(topoRoot + "/topology/nodes/*/properties"); err != nil {
		klog.Fatalf("glob error: %s", err)
		return topologyInfoMap
	}

	for _, nodeFile := range nodeFiles {
		klog.V(4).Info("Parsing " + nodeFile)

		// Parse render device minor number
		renderMinor, e := ParseTopologyProperties(nodeFile, topoDrmRenderMinorRe)
		if e != nil {
			klog.Error(e)
			continue
		}

		if renderMinor <= 0 {
			continue
		}

		// Parse unique ID
		locationId, e := ParseTopologyProperties(nodeFile, topoLocationIdRe)
		if e != nil {
			klog.Error(e)
			continue
		}

		// Parse domain
		domain, e := ParseTopologyProperties(nodeFile, topoDomainRe)
		if e != nil {
			klog.Error(e)
			continue
		}

		dev := (locationId >> 3) & 0x1f
		bus := (locationId >> 8) & 0xff
		devID := fmt.Sprintf("%04x:%02x:%02x:0", domain, bus, dev)

		// CPX exposes one partition per XCC. KFD reports num_xcc per
		// active partition, so group sibling nodes by their physical GPU.
		total := xccByGPU[devID]
		n, err := ParseTopologyProperties(nodeFile, topoNumXCCRe)
		switch {
		case errors.Is(err, errTopologyPropertyMissing):
			total.missing = true
		case err != nil || n <= 0:
			total.invalid = true
		default:
			total.count += int(n)
		}
		xccByGPU[devID] = total

		// Extract node ID from file path
		nodeIndex := filepath.Base(filepath.Dir(nodeFile))
		nodeId, err := strconv.Atoi(nodeIndex)
		if err != nil {
			klog.Errorf("Failed to convert node index %s to int: %v", nodeIndex, err)
			continue
		}

		// Parse SIMD count
		simdCount, e := ParseTopologyProperties(nodeFile, topoSimdCountRe)
		if e != nil {
			klog.Warningf("Failed to parse simd_count from %s: %v", nodeFile, e)
			simdCount = 0 // Default to 0 if not available
		}

		// Parse SIMD per CU
		simdPerCU, e := ParseTopologyProperties(nodeFile, topoSimdPerCuRe)
		if e != nil {
			klog.Warningf("Failed to parse simd_per_cu from %s: %v", nodeFile, e)
			simdPerCU = 1 // Default to 1 to avoid division by zero
		}

		// Calculate CU count
		cuCount := 0
		if simdPerCU > 0 {
			cuCount = int(simdCount / simdPerCU)
		}

		// Parse VRAM information from mem_banks
		var vramBytes uint64 = 0
		vramPropertiesPath := fmt.Sprintf("%s/topology/nodes/%d/mem_banks/0/properties", topoRoot, nodeId)
		vramSize, e := ParseTopologyProperties(vramPropertiesPath, topoSizeInBytesRe)
		if e != nil {
			klog.Warningf("Failed to parse VRAM size from %s: %v", vramPropertiesPath, e)
			// VRAM parsing failed, continue with 0
		} else {
			vramBytes = uint64(vramSize)
			klog.V(4).Infof("Found VRAM size: %d bytes for renderD%d", vramBytes, renderMinor)
		}

		gfxTargetVersion, e := ParseTopologyProperties(nodeFile, topoGfxTargetVersionRe)
		if e != nil {
			klog.Warningf("Failed to parse gfx_target_version from %s: %v", nodeFile, e)
		}
		capability, e := ParseTopologyProperties(nodeFile, topoCapabilityRe)
		if e != nil {
			klog.Warningf("Failed to parse capability from %s: %v", nodeFile, e)
		}
		asicRevision := capability >> 22 & 0xf // HSA_CAP_ASIC_REVISION_MASK

		// Create topology info structure
		topologyInfoMap[int(renderMinor)] = &TopologyInfo{
			RenderDeviceID: int(renderMinor),
			UniqueID:       devID,
			NodeID:         nodeId,
			SimdCount:      int(simdCount),
			SimdPerCU:      int(simdPerCU),
			CUCount:        cuCount,
			VramBytes:      vramBytes,
			GfxTarget:      GfxTargetName(gfxTargetVersion, asicRevision),
		}
	}

	for _, info := range topologyInfoMap {
		total := xccByGPU[info.UniqueID]
		// All siblings omitting num_xcc is the legacy case. A partial
		// sum would overstate each partition's memory and compute share.
		if total.invalid || (total.missing && total.count > 0) {
			info.xccIncomplete = true
			continue
		}
		info.GPUXCCCount = total.count
	}
	return topologyInfoMap
}
