package update

import (
	"bytes"
	"encoding/json"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
)

const retainedDetector = "plate/models/detector.tflite"
const legacyProgressFile = "/run/np1-control/full-update-pending"

// FullUpdateProgress reports a running full transaction without depending on
// the Unix socket of the updater service being replaced.
func FullUpdateProgress() string {
	for _, file := range []string{"/run/np1-control-full-update/version", legacyProgressFile} {
		data, err := os.ReadFile(file)
		if err == nil && stableTag.MatchString("v"+string(data)) {
			return string(data)
		}
	}
	return ""
}

type fullManifest struct {
	AssetSize  int64           `json:"assetSize"`
	AssetSHA   string          `json:"assetSha256"`
	Detector   string          `json:"detectorSha256"`
	Files      []fullFile      `json:"files"`
	Transition *fullTransition `json:"transition,omitempty"`
}

// Keep the outer manifest readable by 0.8.6, but never silently skip a
// required part of the signed full-update contract.
func (p *fullManifest) UnmarshalJSON(raw []byte) error {
	type fields fullManifest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode((*fields)(p))
}

type fullFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	SHA  string `json:"sha256"`
}

var fullUnits = []string{
	"np1-control.service", "np1-control-ap.service", "np1-control-apn.service", "np1-control-broker.service",
	"np1-control-firewall.service", "np1-control-led.service", "np1-control-led-autostart.service",
	"np1-control-modem.service", "np1-control-native.service", "np1-control-numbershare.service",
	"np1-control-numbershare-register.service", "np1-control-ota-guard.service", "np1-control-plate.service",
	"np1-control-tailscale.service", "np1-control-update.service", "np1-control-update-recover.service",
	"np1-control-uplink.service", "np1-control-uplink-settings.path",
}

var managedName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
var nativeFile = regexp.MustCompile(`^experimental/(?:ncc-[a-z0-9-]+|libncc-driverec-hook\.so)$`)
var runtimeTool = regexp.MustCompile(`^tools/[a-zA-Z0-9][a-zA-Z0-9_.-]*\.(?:sh|py|pub)$`)
var fullUnitName = regexp.MustCompile(`^np1-control(?:-[a-z0-9]+(?:-[a-z0-9]+)*)?\.(?:service|path|timer|socket)$`)

func fullPathAllowed(name string) bool {
	switch name {
	case "bin/ncc", "vpn/bin/tailscale", "vpn/bin/tailscaled", "vpn/source.json", "plate/libonnxruntime.so.1.30.0", "plate/models/LICENSE":
		return true
	case "tools/official-update.pub":
		return false
	}
	if source, ok := strings.CutPrefix(name, "systemd/"); ok {
		return len(source) <= 128 && fullUnitName.MatchString(source)
	}
	if source, ok := strings.CutPrefix(name, "plate/licenses/"); ok {
		return managedName.MatchString(source)
	}
	if source, ok := strings.CutPrefix(name, "plate/"); ok {
		return validPlatePath(source)
	}
	return path.Clean(name) == name && (nativeFile.MatchString(name) || runtimeTool.MatchString(name))
}

func validFullManifest(m manifest) bool {
	p := m.Full
	if p.AssetSize < 1 || p.AssetSize > maxFull || !hashValid(p.AssetSHA) || !hashValid(p.Detector) || len(p.Files) > 256 {
		return false
	}
	files := make(map[string]string, len(p.Files))
	var size int64
	for _, file := range p.Files {
		if !fullPathAllowed(file.Path) || files[file.Path] != "" || !hashValid(file.SHA) || file.Size < 1 || file.Size > maxPlate ||
			strings.HasPrefix(file.Path, "systemd/") && file.Size > 64<<10 {
			return false
		}
		files[file.Path] = file.SHA
		size += file.Size
	}
	if size > maxFull || files["bin/ncc"] != m.BinarySHA || files["experimental/libncc-driverec-hook.so"] != m.Hook ||
		files["experimental/ncc-recorder-injector"] != m.Injector || files[retainedDetector] != "" && files[retainedDetector] != p.Detector {
		return false
	}
	for _, name := range []string{"vpn/bin/tailscale", "vpn/bin/tailscaled", "plate/plate-engine", "plate/libonnxruntime.so.1.30.0",
		"plate/models/model-manifest.json", "plate/models/plate-model.json", "tools/verify.sh", "tools/update-install.sh"} {
		if files[name] == "" {
			return false
		}
	}
	for _, unit := range fullUnits {
		if files["systemd/"+unit] == "" {
			return false
		}
	}
	return validFullTransition(p.Transition)
}

func (p *fullManifest) retainsDetector() bool {
	return !slices.ContainsFunc(p.Files, func(file fullFile) bool { return file.Path == retainedDetector })
}
