package update

import (
	"bytes"
	"encoding/json"
	"fmt"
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

type deltaManifest struct {
	From  []string `json:"fromSha256"`
	Size  int64    `json:"assetSize"`
	SHA   string   `json:"assetSha256"`
	Reuse []int    `json:"reuse"`
}

type fullManifest struct {
	Delta      *deltaManifest `json:"delta,omitempty"`
	usingDelta bool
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
	if delta := p.Delta; delta != nil {
		if delta.Size <= 0 || delta.Size >= p.AssetSize || !hashValid(delta.SHA) || len(delta.Reuse) == 0 {
			return false
		}
		if len(delta.From) == 0 {
			return false
		}
		for i, hash := range delta.From {
			if !slices.Contains(m.From, hash) || i > 0 && hash <= delta.From[i-1] {
				return false
			}
		}
		last := -1
		for _, i := range delta.Reuse {
			if i <= last || i >= len(p.Files) {
				return false
			}
			f := p.Files[i]
			if strings.HasPrefix(f.Path, "systemd/") || f.Path == "plate/models/model-manifest.json" || f.Path == "bin/ncc" && m.Version != handoffVersion {
				return false
			}
			last = i
		}
	}
	return validFullTransition(p.Transition)
}

func (p *fullManifest) retainsDetector() bool {
	return !slices.ContainsFunc(p.Files, func(file fullFile) bool { return file.Path == retainedDetector })
}

// The transient worker exits independently of the updater's cached status.
// Store only byte counts and the target in the updater runtime directory.
const spaceFailurePath = "/run/np1-control-update/space-failure.json"

type spaceFailure struct {
	Version           string
	Legacy            bool
	Needed, Available int64
	ArchiveSize       int64
	Kind              string
}

func (e *spaceFailure) Error() string {
	switch e.Kind {
	case "sd-full":
		return "更新失敗：SDカードの空き容量が不足しました。空き容量を確保してください。"
	case "internal-full":
		return "更新失敗：内部ストレージの空き容量が不足しました。空き容量を確保してください。"
	case "download-idle":
		return "更新失敗：配備ファイルの受信が2分間進まなかったため中止しました。通信状態を確認して再試行してください。"
	case "download-timeout":
		return "更新失敗：配備ファイルの取得が制限時間の60分を超えました。より速い回線で再試行してください。"
	case "download":
		return "更新失敗：配備ファイルのダウンロードに失敗しました。通信状態を確認して再試行してください。"
	case "archive-integrity":
		return "更新失敗：取得した配備ファイルのサイズ、ハッシュまたはZIP形式が不正です。更新は適用していません。"
	case "metadata":
		return "更新失敗：公開されている更新情報または署名を確認できませんでした。"
	case "apply":
		return "更新失敗：配備の準備または動作確認に失敗しました。更新結果を確認してください。"
	case "archive":
		return "更新失敗：配備ファイルを取得・検証できませんでした。通信と保存先を確認してください。"
	}
	const mib = 1 << 20
	return fmt.Sprintf("更新失敗：内部ストレージの空き容量が不足しています（必要 %d MiB、空き %d MiB、不足 %d MiB）。空き容量を確保してください。", (e.Needed+mib-1)/mib, e.Available/mib, (e.Needed-e.Available+mib-1)/mib)
}

func readSpaceFailure(path, version string, legacy bool) *spaceFailure {
	data, err := os.ReadFile(path)
	var failure spaceFailure
	if err != nil || json.Unmarshal(data, &failure) != nil || failure.Version != version || failure.Legacy != legacy {
		return nil
	}
	switch failure.Kind {
	case "sd-full", "internal-full", "archive", "download-idle", "download-timeout", "download", "archive-integrity", "metadata", "apply":
	case "":
		if failure.Available < 0 || failure.Needed <= failure.Available || failure.Needed > 4<<30 || failure.ArchiveSize < 0 || failure.ArchiveSize > maxFull {
			return nil
		}
	default:
		return nil
	}
	return &failure
}

func LegacySpaceFailure(version string) string {
	if failure := readSpaceFailure(spaceFailurePath, version, true); failure != nil {
		return failure.Error()
	}
	return ""
}
