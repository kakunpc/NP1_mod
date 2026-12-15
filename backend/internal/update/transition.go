package update

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"path"
	"regexp"
	"strings"
)

type fullTransition struct {
	Firmware []firmwareProfile `json:"firmware,omitempty"`
	Key      *keyTransition    `json:"key,omitempty"`
	Data     []dataTransition  `json:"data,omitempty"`
}

type firmwareProfile struct {
	Version  string `json:"version"`
	DriveRec string `json:"driveRecSha256"`
	Update   string `json:"updateSha256"`
	Apl      string `json:"aplSha256"`
}

type keyTransition struct {
	Next  string `json:"next"`
	Proof string `json:"proof"`
}

type dataTransition struct {
	Path       string          `json:"path"`
	From       int             `json:"from"`
	To         int             `json:"to"`
	Operations []dataOperation `json:"operations,omitempty"`
	Converter  string          `json:"converter,omitempty"`
}

type dataOperation struct {
	Kind  string          `json:"kind"`
	Field string          `json:"field"`
	To    string          `json:"to,omitempty"`
	Value json.RawMessage `json:"value,omitempty"`
}

const migrationLimit = 8 << 20
const dataVersionField = "schemaVersion"

var firmwareBuild = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,79}$`)

func managedDataPath(name string) bool {
	parts := strings.Split(name, "/")
	if len(parts) < 2 || len(parts) > 5 || path.Clean(name) != name || (parts[0] != "config" && parts[0] != "state") {
		return false
	}
	for _, part := range parts[1:] {
		if !managedName.MatchString(part) {
			return false
		}
	}
	return len(name) <= 200
}

func validFullTransition(t *fullTransition) bool {
	if t == nil {
		return true
	}
	if len(t.Firmware) > 16 || len(t.Data) > 32 {
		return false
	}
	for _, f := range t.Firmware {
		if !firmwareBuild.MatchString(f.Version) || !hashValid(f.DriveRec) || !hashValid(f.Update) || !hashValid(f.Apl) {
			return false
		}
	}
	seen := make(map[string]bool, len(t.Data))
	for _, data := range t.Data {
		if !managedDataPath(data.Path) || seen[data.Path] || data.From < 0 || data.To <= data.From {
			return false
		}
		seen[data.Path] = true
		if data.Converter != "" {
			if len(data.Converter) > 64 || !managedName.MatchString(data.Converter) || len(data.Operations) != 0 {
				return false
			}
			continue
		}
		if !strings.HasSuffix(data.Path, ".json") || len(data.Operations) == 0 || len(data.Operations) > 64 {
			return false
		}
		for _, op := range data.Operations {
			if !managedName.MatchString(op.Field) || op.Field == dataVersionField || len(op.Field) > 120 {
				return false
			}
			switch op.Kind {
			case "rename":
				if !managedName.MatchString(op.To) || op.To == dataVersionField || op.To == op.Field || len(op.To) > 120 || len(op.Value) != 0 {
					return false
				}
			case "default":
				if op.To != "" || len(op.Value) > 8192 || !json.Valid(op.Value) {
					return false
				}
			case "remove":
				if op.To != "" || len(op.Value) != 0 {
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}

func keyTransitionMessage(version string, current, next ed25519.PublicKey) []byte {
	return []byte("np1cc-update-key-v1\x00" + version + "\x00" + hex.EncodeToString(current) + "\x00" + hex.EncodeToString(next))
}

func verifyKeyTransition(m manifest, current ed25519.PublicKey) bool {
	if m.Full.Transition == nil || m.Full.Transition.Key == nil {
		return true
	}
	rotation := m.Full.Transition.Key
	if !hashValid(rotation.Next) || rotation.Next == hex.EncodeToString(current) || len(rotation.Proof) != 2*ed25519.SignatureSize {
		return false
	}
	public, err := hex.DecodeString(rotation.Next)
	if err != nil {
		return false
	}
	proof, err := hex.DecodeString(rotation.Proof)
	return err == nil && ed25519.Verify(public, keyTransitionMessage(m.Version, current, public), proof)
}

func migrateJSON(raw []byte, plan dataTransition) ([]byte, error) {
	var values map[string]json.RawMessage
	if len(raw) > migrationLimit || json.Unmarshal(raw, &values) != nil || values == nil {
		return nil, errors.New("移行元の設定・データ形式が不正です")
	}
	var version int
	if value, exists := values[dataVersionField]; exists && (string(value) == "null" || json.Unmarshal(value, &version) != nil) {
		return nil, errors.New("移行元のデータ版が不正です")
	}
	if version != plan.From {
		return nil, errors.New("設定・データの移行元バージョンが一致しません")
	}
	for _, op := range plan.Operations {
		switch op.Kind {
		case "rename":
			if value, exists := values[op.Field]; exists {
				if _, collision := values[op.To]; collision {
					return nil, errors.New("移行先の設定値が既に存在します")
				}
				values[op.To] = value
				delete(values, op.Field)
			}
		case "default":
			if _, exists := values[op.Field]; !exists {
				values[op.Field] = op.Value
			}
		case "remove":
			delete(values, op.Field)
		}
	}
	values[dataVersionField], _ = json.Marshal(plan.To)
	result, err := json.MarshalIndent(values, "", "  ")
	if err == nil && len(result) >= migrationLimit {
		return nil, errors.New("移行後の設定・データが上限を超えました")
	}
	return append(result, '\n'), err
}

// ConvertData is the versioned stdin/stdout interface of the signed candidate.
// Future releases can register converters for their own data formats without
// teaching the already-installed updater how to parse those formats.
func ConvertData(name string, from, to int, in io.Reader, out io.Writer) error {
	if name != "json-version-v1" {
		return errors.New("unknown candidate data converter")
	}
	data, err := io.ReadAll(io.LimitReader(in, migrationLimit+1))
	if err != nil {
		return err
	}
	result, err := migrateJSON(data, dataTransition{From: from, To: to})
	if err != nil {
		return err
	}
	_, err = out.Write(result)
	return err
}
