package app

import (
	"path/filepath"
	"slices"
	"strings"

	"sermo/internal/config"
	"sermo/internal/hostfs"
	"sermo/internal/web"
)

const (
	appLineSeparator = "\n"

	dmiIDPath      = "/sys/class/dmi/id"
	hypervisorPath = "/sys/hypervisor/type"
	cpuInfoPath    = "/proc/cpuinfo"

	// Container markers, as systemd-detect-virt reads them.
	systemdContainerPath = "/run/systemd/container"
	initEnvironPath      = "/proc/1/environ"
	podmanMarkerPath     = "/run/.containerenv"
	dockerMarkerPath     = "/.dockerenv"
	containerEnvPrefix   = "container="
)

const (
	dmiFieldSysVendor      = "sys_vendor"
	dmiFieldProductName    = "product_name"
	dmiFieldProductVersion = "product_version"
	dmiFieldBoardVendor    = "board_vendor"
	dmiFieldBIOSVendor     = "bios_vendor"
	dmiFieldChassisVendor  = "chassis_vendor"
)

const (
	hostTypeKindBareMetal      = "bare_metal"
	hostTypeKindContainer      = "container"
	hostTypeKindUnknown        = "unknown"
	hostTypeKindVirtualMachine = "virtual_machine"
	hostTypeLabelBareMetal     = "bare metal"
	hostTypeLabelContainer     = "container"
	hostTypeLabelDocker        = "Docker container"
	hostTypeLabelLXC           = "LXC container"
	hostTypeLabelNspawn        = "systemd-nspawn container"
	hostTypeLabelPodman        = "Podman container"
	hostTypeLabelAlibabaCloud  = "Alibaba Cloud VM"
	hostTypeLabelAmazonEC2     = "Amazon EC2 VM"
	hostTypeLabelAppleVirtual  = "Apple Virtualization VM"
	hostTypeLabelBhyve         = "bhyve VM"
	hostTypeLabelDigitalOcean  = "DigitalOcean VM"
	hostTypeLabelGCE           = "Google Compute Engine VM"
	hostTypeLabelHyperV        = "Hyper-V VM"
	hostTypeLabelKVM           = "KVM/QEMU VM"
	hostTypeLabelOpenStack     = "OpenStack VM"
	hostTypeLabelOracleCloud   = "Oracle Cloud VM"
	hostTypeLabelParallels     = "Parallels VM"
	hostTypeLabelQEMU          = "QEMU VM"
	hostTypeLabelTencentCloud  = "Tencent Cloud VM"
	hostTypeLabelUnknown       = hostTypeKindUnknown
	hostTypeLabelVirtual       = "virtual machine"
	hostTypeLabelVirtualBox    = "VirtualBox VM"
	hostTypeLabelVMware        = "VMware VM"
	hostTypeLabelXen           = "Xen VM"
	hostTypePlatformAlibaba    = "alibaba_cloud"
	hostTypePlatformAmazonEC2  = "amazon_ec2"
	hostTypePlatformApple      = "apple_virtualization"
	hostTypePlatformBhyve      = "bhyve"
	hostTypePlatformDigital    = "digitalocean"
	hostTypePlatformDocker     = string(config.RuntimeDocker)
	hostTypePlatformGCE        = "gce"
	hostTypePlatformHyperV     = "hyperv"
	hostTypePlatformKVM        = "kvm"
	hostTypePlatformLXC        = string(config.RuntimeLXC)
	hostTypePlatformLXCLibvirt = "lxc-libvirt"
	hostTypePlatformNspawn     = string(config.RuntimeNspawn)
	hostTypePlatformOpenStack  = "openstack"
	hostTypePlatformOracle     = "oracle_cloud"
	hostTypePlatformParallels  = "parallels"
	hostTypePlatformPodman     = string(config.RuntimePodman)
	hostTypePlatformQEMU       = "qemu"
	hostTypePlatformTencent    = "tencent_cloud"
	hostTypePlatformVirtual    = "virtualized"
	hostTypePlatformVirtualBox = "virtualbox"
	hostTypePlatformVMware     = "vmware"
	hostTypePlatformXen        = "xen"
)

type hostTypeFact struct {
	key   string
	value string
}

func hostTypeInfo(env config.RuntimeEnvironment) *web.HostTypeInfo {
	const configured = "configured runtime environment"
	switch {
	case env.IsContainer():
		info := containerHostType(string(env), configured)
		return &info
	case env == config.RuntimeNative:
		return &web.HostTypeInfo{Kind: hostTypeKindBareMetal, Label: hostTypeLabelBareMetal, Detail: configured}
	case env == config.RuntimeVM:
		return &web.HostTypeInfo{Kind: hostTypeKindVirtualMachine, Label: hostTypeLabelVirtual, Detail: configured}
	}
	info := detectHostType(hostfs.ReadFile)
	return &info
}

func detectHostType(readFile func(string) ([]byte, error)) web.HostTypeInfo {
	// A container shares its host's kernel, so DMI and cpuinfo describe the
	// machine underneath it and must not decide the type.
	if info, ok := detectContainer(readFile); ok {
		return info
	}

	facts := readDMIHostTypeFacts(readFile)
	if platform, label := virtualPlatformFromText(joinHostTypeFacts(facts)); platform != "" {
		return web.HostTypeInfo{
			Kind:     hostTypeKindVirtualMachine,
			Platform: platform,
			Label:    label,
			Detail:   hostTypeFactDetail(facts),
		}
	}

	if typ, ok := readHostTypeFile(readFile, hypervisorPath); ok && strings.EqualFold(typ, hostTypePlatformXen) {
		return web.HostTypeInfo{
			Kind:     hostTypeKindVirtualMachine,
			Platform: hostTypePlatformXen,
			Label:    hostTypeLabelXen,
			Detail:   hypervisorPath + "=" + hostTypePlatformXen,
		}
	}

	if cpuinfo, ok := readHostTypeFile(readFile, cpuInfoPath); ok {
		if platform, label := virtualPlatformFromCPU(cpuinfo); platform != "" {
			return web.HostTypeInfo{
				Kind:     hostTypeKindVirtualMachine,
				Platform: platform,
				Label:    label,
				Detail:   "CPU hypervisor vendor",
			}
		}
		if cpuHasHypervisorFlag(cpuinfo) {
			return web.HostTypeInfo{
				Kind:     hostTypeKindVirtualMachine,
				Platform: hostTypePlatformVirtual,
				Label:    hostTypeLabelVirtual,
				Detail:   "CPU hypervisor flag",
			}
		}
	}

	if len(facts) > 0 {
		return web.HostTypeInfo{
			Kind:   hostTypeKindBareMetal,
			Label:  hostTypeLabelBareMetal,
			Detail: hostTypeFactDetail(facts),
		}
	}

	return web.HostTypeInfo{Kind: hostTypeKindUnknown, Label: hostTypeLabelUnknown}
}

func detectContainer(readFile func(string) ([]byte, error)) (web.HostTypeInfo, bool) {
	if manager, ok := readHostTypeFile(readFile, systemdContainerPath); ok {
		return containerHostType(manager, systemdContainerPath+"="+manager), true
	}
	// LXC sets container= in PID 1's environment whatever init runs inside,
	// so this also covers OpenRC containers that never write the systemd file.
	if environ, err := readFile(initEnvironPath); err == nil {
		for entry := range strings.SplitSeq(string(environ), "\x00") {
			if manager, ok := strings.CutPrefix(entry, containerEnvPrefix); ok && manager != "" {
				return containerHostType(manager, initEnvironPath+" "+entry), true
			}
		}
	}
	// Both markers may be empty files: their existence is the signal.
	if _, err := readFile(podmanMarkerPath); err == nil {
		return containerHostType(hostTypePlatformPodman, podmanMarkerPath), true
	}
	if _, err := readFile(dockerMarkerPath); err == nil {
		return containerHostType(hostTypePlatformDocker, dockerMarkerPath), true
	}
	return web.HostTypeInfo{}, false
}

func containerHostType(manager, detail string) web.HostTypeInfo {
	platform := strings.ToLower(strings.TrimSpace(manager))
	label := hostTypeLabelContainer
	switch platform {
	case hostTypePlatformLXC, hostTypePlatformLXCLibvirt:
		label = hostTypeLabelLXC
	case hostTypePlatformNspawn:
		label = hostTypeLabelNspawn
	case hostTypePlatformDocker:
		label = hostTypeLabelDocker
	case hostTypePlatformPodman:
		label = hostTypeLabelPodman
	}
	return web.HostTypeInfo{
		Kind:     hostTypeKindContainer,
		Platform: platform,
		Label:    label,
		Detail:   detail,
	}
}

func readDMIHostTypeFacts(readFile func(string) ([]byte, error)) []hostTypeFact {
	files := []string{
		dmiFieldSysVendor,
		dmiFieldProductName,
		dmiFieldProductVersion,
		dmiFieldBoardVendor,
		dmiFieldBIOSVendor,
		dmiFieldChassisVendor,
	}
	facts := make([]hostTypeFact, 0, len(files))
	for _, name := range files {
		value, ok := readHostTypeFile(readFile, filepath.Join(dmiIDPath, name))
		if !ok || ignoredDMIValue(value) {
			continue
		}
		facts = append(facts, hostTypeFact{key: name, value: value})
	}
	return facts
}

func readHostTypeFile(readFile func(string) ([]byte, error), path string) (string, bool) {
	b, err := readFile(path)
	if err != nil {
		return "", false
	}
	value := strings.TrimSpace(string(b))
	return value, value != ""
}

func ignoredDMIValue(value string) bool {
	switch normalizeHostTypeText(value) {
	case "", "0", "none", "not specified", "default string", "to be filled by o e m",
		"system manufacturer", "system product name", "system version":
		return true
	default:
		return false
	}
}

func joinHostTypeFacts(facts []hostTypeFact) string {
	parts := make([]string, 0, len(facts))
	for _, fact := range facts {
		parts = append(parts, fact.value)
	}
	return strings.Join(parts, " ")
}

func hostTypeFactDetail(facts []hostTypeFact) string {
	preferred := []string{dmiFieldSysVendor, dmiFieldProductName, dmiFieldProductVersion}
	seen := map[string]bool{}
	parts := make([]string, 0, len(preferred))
	for _, key := range preferred {
		for _, fact := range facts {
			if fact.key != key || seen[fact.value] {
				continue
			}
			seen[fact.value] = true
			parts = append(parts, fact.value)
		}
	}
	if len(parts) == 0 {
		for _, fact := range facts {
			if seen[fact.value] {
				continue
			}
			seen[fact.value] = true
			parts = append(parts, fact.value)
		}
	}
	return strings.Join(parts, " ")
}

// virtualPlatformTextMatches is read-only and ordered by detection priority.
var virtualPlatformTextMatches = []struct {
	needles  []string
	platform string
	label    string
}{
	{[]string{"vmware"}, hostTypePlatformVMware, hostTypeLabelVMware},
	{[]string{"microsoft corporation virtual machine", "hyper v", "microsoft hv"}, hostTypePlatformHyperV, hostTypeLabelHyperV},
	{[]string{"virtualbox", "innotek"}, hostTypePlatformVirtualBox, hostTypeLabelVirtualBox},
	{[]string{"kvm", "qemu", "rhev", "ovirt", "bochs"}, hostTypePlatformKVM, hostTypeLabelKVM},
	{[]string{"xen"}, hostTypePlatformXen, hostTypeLabelXen},
	{[]string{"parallels"}, hostTypePlatformParallels, hostTypeLabelParallels},
	{[]string{"bhyve"}, hostTypePlatformBhyve, hostTypeLabelBhyve},
	{[]string{"amazon ec2"}, hostTypePlatformAmazonEC2, hostTypeLabelAmazonEC2},
	{[]string{"google compute engine"}, hostTypePlatformGCE, hostTypeLabelGCE},
	{[]string{"digitalocean"}, hostTypePlatformDigital, hostTypeLabelDigitalOcean},
	{[]string{"openstack"}, hostTypePlatformOpenStack, hostTypeLabelOpenStack},
	{[]string{"oracle cloud"}, hostTypePlatformOracle, hostTypeLabelOracleCloud},
	{[]string{"alibaba cloud"}, hostTypePlatformAlibaba, hostTypeLabelAlibabaCloud},
	{[]string{"tencent cloud"}, hostTypePlatformTencent, hostTypeLabelTencentCloud},
	{[]string{"apple virtualization", "virtualmac"}, hostTypePlatformApple, hostTypeLabelAppleVirtual},
	{[]string{hostTypeLabelVirtual}, hostTypePlatformVirtual, hostTypeLabelVirtual},
}

func virtualPlatformFromText(text string) (string, string) {
	normalized := normalizeHostTypeText(text)
	for _, match := range virtualPlatformTextMatches {
		for _, needle := range match.needles {
			if strings.Contains(normalized, needle) {
				return match.platform, match.label
			}
		}
	}
	return "", ""
}

// virtualPlatformCPUMatches is read-only and ordered by detection priority.
var virtualPlatformCPUMatches = []struct {
	needle   string
	platform string
	label    string
}{
	{"kvmkvmkvm", hostTypePlatformKVM, hostTypeLabelKVM},
	{"microsoft hv", hostTypePlatformHyperV, hostTypeLabelHyperV},
	{"vmwarevmware", hostTypePlatformVMware, hostTypeLabelVMware},
	{"vboxvboxvbox", hostTypePlatformVirtualBox, hostTypeLabelVirtualBox},
	{"xenvmmxenvmm", hostTypePlatformXen, hostTypeLabelXen},
	{"bhyve bhyve", hostTypePlatformBhyve, hostTypeLabelBhyve}, //nolint:dupword // CPUID vendor string repeats the hypervisor token
	{"tcgtcgtcgtcg", hostTypePlatformQEMU, hostTypeLabelQEMU},
}

func virtualPlatformFromCPU(cpuinfo string) (string, string) {
	normalized := normalizeHostTypeText(cpuinfo)
	for _, match := range virtualPlatformCPUMatches {
		if strings.Contains(normalized, match.needle) {
			return match.platform, match.label
		}
	}
	return "", ""
}

func cpuHasHypervisorFlag(cpuinfo string) bool {
	for line := range strings.SplitSeq(cpuinfo, appLineSeparator) {
		name, flags, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(strings.ToLower(name)) {
		case "flags", "features":
			if slices.Contains(strings.Fields(flags), "hypervisor") {
				return true
			}
		}
	}
	return false
}

var hostTypeTextReplacer = strings.NewReplacer(
	"_", " ",
	"-", " ",
	".", " ",
	",", " ",
	"(", " ",
	")", " ",
	"/", " ",
)

func normalizeHostTypeText(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))

	s = hostTypeTextReplacer.Replace(s)
	return strings.Join(strings.Fields(s), " ")
}
