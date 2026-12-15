"""Files that make an NP1CC bundle eligible for a full device installation."""

from pathlib import Path

REQUIRED_RUNTIME = (
    "tools/official-update.pub",
    "tools/update-install.sh",
    "tools/update-remove.sh",
    "systemd/np1-control-update.service",
    "systemd/np1-control-update-recover.service",
    "systemd/np1-control-uplink-settings.path",
    "vpn/bin/tailscale",
    "vpn/bin/tailscaled",
    "plate/plate-engine",
    "plate/libonnxruntime.so.1.30.0",
    "plate/models/detector.tflite",
    "plate/models/ocr.tflite",
    "plate/models/ocr-kana.tflite",
    "plate/models/ocr-classification.tflite",
    "plate/models/ppocrv6_rec.onnx",
    "plate/models/ppocrv6s_r5_rec.onnx",
    "plate/models/plate-model.json",
)


REQUIRED_EXPERIMENTAL = (
    "libncc-driverec-hook.so",
    "ncc-recorder-injector",
    "ncc-native-setting-helper",
    "ncc-native-alexa-helper",
    "ncc-native-setting-extended-helper",
    "ncc-native-setting-choice-helper",
    "ncc-native-setting-notification-helper",
    "ncc-native-audio-helper",
    "ncc-native-operations-helper",
    "ncc-native-wifi-sta-helper",
    "ncc-stock-start-helper",
)


def missing_full_install_files(bundle: Path) -> list[str]:
    paths = REQUIRED_RUNTIME + tuple(f"experimental/{name}" for name in REQUIRED_EXPERIMENTAL)
    return [name for name in paths if not (bundle / name).is_file()]
