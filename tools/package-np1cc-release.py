"""Sign a Linux/ARM64 NP1CC installation bundle and optional compatible update."""

import argparse
import gzip
import hashlib
import json
import re
import subprocess
import sys
import zipfile
from pathlib import Path, PurePosixPath

from cryptography.hazmat.primitives import serialization
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey

from full_install_contract import missing_full_install_files


ROOT = Path(__file__).resolve().parents[1]
ALLOWED_ROOTS = {'bin', 'experimental', 'licenses', 'plate', 'systemd', 'tools', 'vpn'}
ALLOWED_FILES = {'LICENSE', 'THIRD_PARTY_LICENSES.md', 'SHA256SUMS', 'build-info.txt', 'dependency-inventory.json'}
PRIVATE_DIRS = {'docs_private', 'resources', 'tmp'}
PRIVATE_SUFFIXES = {'.dump', '.gpx', '.jks', '.key', '.keystore', '.log', '.mov', '.mp4', '.nmea', '.p12', '.pcap', '.pem', '.pfx'}
MAX_PLATE_SIZE = 96 << 20
MAX_FULL_SIZE = 384 << 20


def sha(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def signed(output: Path, name: str, data: dict, key: Ed25519PrivateKey) -> None:
    raw = json.dumps(data, indent=2, sort_keys=True).encode('utf-8') + b'\n'
    (output / name).write_bytes(raw)
    (output / f'{name}.sig').write_bytes(key.sign(raw))


def plate_update(bundle: Path, output: Path, base_ref: str) -> dict:
    prior = json.loads(subprocess.check_output(
        ['git', 'show', f'{base_ref}:models/plate/model-manifest.json'], cwd=ROOT))['files']
    plate = bundle / 'plate'
    models = json.loads((plate / 'models/model-manifest.json').read_bytes())['files']
    changed = {'plate-engine', 'models/model-manifest.json', 'models/LICENSING.md',
               'models/README.md', 'models/notices/PP-OCRv5-Apache-2.0.txt'}
    requires = {'libonnxruntime.so.1.30.0': sha((plate / 'libonnxruntime.so.1.30.0').read_bytes())}
    for name, digest in models.items():
        if not re.fullmatch(r'[A-Za-z0-9_-][A-Za-z0-9_.-]*\.(?:tflite|onnx|mnn|json)', name):
            raise ValueError(f'Invalid model filename: {name}')
        path = 'models/' + name
        if sha((plate / path).read_bytes()) != digest:
            raise ValueError(f'Model checksum mismatch: {name}')
        if name == 'detector.tflite' or prior.get(name) == digest:
            requires[path] = digest
        else:
            changed.add(path)
    if 'models/plate-model.json' not in changed or 'models/detector.tflite' not in requires:
        raise ValueError('The plate update needs a changed configuration and an installed detector')
    files = []
    archive = output / 'np1cc-update-plate.zip'
    with zipfile.ZipFile(archive, 'w', compression=zipfile.ZIP_DEFLATED, compresslevel=6) as release:
        for path in sorted(changed):
            data = (plate / path).read_bytes()
            files.append({'path': path, 'size': len(data), 'sha256': sha(data)})
            release.writestr(path, data)
    size = archive.stat().st_size
    if size > MAX_PLATE_SIZE or sum(file['size'] for file in files) > MAX_PLATE_SIZE:
        raise ValueError('Plate update exceeds the updater size limit')
    return {'assetSize': size, 'assetSha256': sha(archive.read_bytes()), 'files': files, 'requires': requires}


def full_update(bundle: Path, output: Path, staged: list[tuple[PurePosixPath, Path]], include_detector: bool) -> dict:
    retained = {'tools/official-update.pub'}
    if not include_detector:
        retained.add('plate/models/detector.tflite')
    managed_roots = {'bin', 'experimental', 'plate', 'systemd', 'tools', 'vpn'}
    files = []
    archive = output / 'np1cc-update-full.zip'
    with zipfile.ZipFile(archive, 'w', compression=zipfile.ZIP_DEFLATED, compresslevel=6) as release:
        for relative, path in staged:
            name = relative.as_posix()
            if relative.parts[0] not in managed_roots or name in retained:
                continue
            data = path.read_bytes()
            files.append({'path': name, 'size': len(data), 'sha256': sha(data)})
            release.writestr(name, data)
    size = archive.stat().st_size
    if size > MAX_FULL_SIZE or sum(file['size'] for file in files) > MAX_FULL_SIZE:
        raise ValueError('Full update exceeds the updater size limit')
    return {'assetSize': size, 'assetSha256': sha(archive.read_bytes()), 'files': files,
            'detectorSha256': sha((bundle / 'plate/models/detector.tflite').read_bytes())}


def delta_update(bundle: Path, output: Path, full: dict, bases: list[Path], handoff: bool) -> dict | None:
    """Keep a full fallback. Only omit payloads which every supplied base can reuse."""
    if not bases:
        return None
    reuse = []
    for i, spec in enumerate(full['files']):
        name = spec['path']
        if name.startswith('systemd/') or name == 'plate/models/model-manifest.json':
            continue
        if name == 'bin/ncc':
            if handoff:  # The legacy installer has already installed this signed binary.
                reuse.append(i)
            continue
        paths = [old.parent.parent / name for old in bases]
        if all(p.is_file() and p.stat().st_size == spec['size'] and sha(p.read_bytes()) == spec['sha256'] for p in paths):
            reuse.append(i)
    if not reuse:
        return None
    archive = output / 'np1cc-update-delta.zip'
    with zipfile.ZipFile(archive, 'x', compression=zipfile.ZIP_DEFLATED, compresslevel=6) as z:
        for i, spec in enumerate(full['files']):
            if i not in reuse:
                data = (bundle / spec['path']).read_bytes()
                if sha(data) != spec['sha256']:
                    raise ValueError('Staged file changed while packaging the delta')
                z.writestr(spec['path'], data)
    size = archive.stat().st_size
    if size >= full['assetSize']:
        archive.unlink()
        return None
    return {'assetSize': size, 'assetSha256': sha(archive.read_bytes()), 'reuse': reuse}


def updater_upgrade(bundle: Path, output: Path, version: str, key: Ed25519PrivateKey) -> None:
    paths = ('bin/ncc', 'systemd/np1-control-update.service', 'systemd/np1-control-update-recover.service',
             'tools/run.sh', 'tools/update-install.sh', 'tools/verify.sh', 'tools/postboot.py')
    archive = output / f'np1cc-updater-v{version}-linux-arm64.zip'
    with zipfile.ZipFile(archive, 'w', compression=zipfile.ZIP_DEFLATED, compresslevel=6) as release:
        sums = []
        for path in paths:
            data = (bundle / path).read_bytes()
            release.writestr(path, data)
            sums.append(f'{sha(data)}  {path}\n')
        release.writestr('SHA256SUMS', ''.join(sums))
    signed(output, 'np1cc-updater.json', {'schema': 1, 'version': version, 'target': 'linux/arm64',
                                        'asset': archive.name, 'size': archive.stat().st_size,
                                        'sha256': sha(archive.read_bytes())}, key)


def release_notices(output: Path, version: str) -> None:
    paths = [ROOT / 'LICENSE', ROOT / 'THIRD_PARTY_LICENSES.md']
    for folder in ('licenses', 'prebuilt/plate-engine/licenses', 'models/plate/notices'):
        paths.extend(path for path in (ROOT / folder).rglob('*') if path.is_file())
    with zipfile.ZipFile(output / f'np1cc-licenses-v{version}.zip', 'w', compression=zipfile.ZIP_DEFLATED) as archive:
        for path in sorted(paths):
            archive.write(path, path.relative_to(ROOT).as_posix())


def staged_files(bundle: Path) -> list[tuple[PurePosixPath, Path]]:
    files = []
    for line in (bundle / 'SHA256SUMS').read_text(encoding='ascii').splitlines():
        digest, separator, filename = line.partition('  ')
        relative = PurePosixPath(filename)
        if (not separator or not re.fullmatch('[0-9a-f]{64}', digest) or not relative.parts
                or relative.is_absolute() or '..' in relative.parts or '\\' in filename
                or relative.suffix.lower() in PRIVATE_SUFFIXES or PRIVATE_DIRS.intersection(filename.lower().split('/'))
                or relative.name.lower() == '.env' or relative.name.lower().startswith('.env.')
                or (relative.parts[0] not in ALLOWED_ROOTS and filename not in ALLOWED_FILES)):
            raise ValueError(f'Unexpected bundle file: {filename}')
        path = bundle.joinpath(*relative.parts)
        if not path.is_file() or path.is_symlink() or not path.resolve().is_relative_to(bundle.resolve()):
            raise ValueError(f'Unexpected bundle file type: {filename}')
        if sha(path.read_bytes()) != digest:
            raise ValueError(f'Bundle checksum mismatch: {filename}')
        if filename == 'build-info.txt':
            info = path.read_text(encoding='utf-8-sig')
            header = info.partition('\n')[0]
            if not re.fullmatch(r'(?:\.\./)?artifacts/ncc/bin/ncc: go\S+', header) or re.search(
                    r'(?<!\w)[A-Za-z]:[/\\]|/(?:home|Users|mnt)/[^/\s]+/', info):
                raise ValueError('Build information contains a host path or has an unexpected format. Rebuild the bundle.')
        files.append((relative, path))
    files.append((PurePosixPath('SHA256SUMS'), bundle / 'SHA256SUMS'))
    return files


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--key', type=Path, required=True, help='Ed25519 PKCS#8 PEM stored outside Git')
    parser.add_argument('--out', type=Path, required=True)
    parser.add_argument('--from-binary', type=Path, action='append', default=[],
                        help='Installed ncc binary tested for Web/broker/worker and state compatibility (repeatable)')
    parser.add_argument('--full-from-binary', type=Path, action='append', default=[],
                        help='Additional tested source allowed only the full deployment ZIP (repeatable)')
    parser.add_argument('--update-only', action='store_true', help='Skip the full installation ZIP')
    scopes = parser.add_mutually_exclusive_group()
    scopes.add_argument('--plate-from-ref', help='Git ref used to identify changed recognition models')
    scopes.add_argument('--full-update', action='store_true', help='Publish the signed full owner deployment payload')
    parser.add_argument('--include-detector', action='store_true', help='Include a detector cleared for redistribution in the full update')
    parser.add_argument('--full-transition', type=Path, help='JSON with supported firmware profiles and versioned data migrations')
    parser.add_argument('--next-signing-key', type=Path, help='Successor Ed25519 key used only to prove a key rotation')
    args = parser.parse_args()
    if (args.include_detector or args.full_transition or args.next_signing_key) and not args.full_update:
        parser.error('detector replacement and transitions require --full-update')
    sources = args.from_binary + args.full_from_binary
    if args.full_from_binary and not args.full_update:
        parser.error('--full-from-binary requires --full-update')
    if (args.update_only or args.plate_from_ref or args.full_update) and not sources:
        parser.error('an update requires at least one --from-binary or --full-from-binary')
    key = serialization.load_pem_private_key(args.key.read_bytes(), password=None)
    if not isinstance(key, Ed25519PrivateKey):
        parser.error('expected an Ed25519 signing key')
    version = json.loads((ROOT / 'frontend/package.json').read_bytes())['version']
    source = (ROOT / 'backend/internal/update/release.go').read_text(encoding='utf8')
    # Old clients must first install a small signed executable. They ignore the
    # companion field, which only the matching new broker may interpret.
    handoff = version == '0.9.3'
    bridge = version == '0.9.1' or handoff
    if bridge and sources and (not args.full_update or args.full_transition or args.next_signing_key):
        parser.error(f'{version} requires --full-update without transitions')
    if not re.fullmatch(r'(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)', version) or not re.search(rf'\bVersion\s*=\s*"{re.escape(version)}"', source):
        parser.error('frontend and backend release versions differ')
    bundle = ROOT / 'artifacts/ncc'
    missing = missing_full_install_files(bundle)
    if missing:
        parser.error(f'full device build required: {", ".join(missing)}')
    binary_path = bundle / 'bin/ncc'
    binary = binary_path.read_bytes()
    contract = json.loads(subprocess.check_output([sys.executable, str(ROOT / 'tools/verify-recorder-artifacts.py'),
                                                   '--json', '--binary', str(binary_path)]))
    files = staged_files(bundle)
    if args.out.exists() and any(args.out.iterdir()):
        parser.error('release output directory must be empty')
    args.out.mkdir(parents=True, exist_ok=True)
    (args.out / 'np1cc-update-ed25519.pub').write_text(key.public_key().public_bytes_raw().hex() + '\n', encoding='ascii')
    if not args.update_only:
        name = f'np1cc-install-v{version}-linux-arm64.zip'
        archive = args.out / name
        with zipfile.ZipFile(archive, 'w', compression=zipfile.ZIP_DEFLATED, compresslevel=6) as release:
            for relative, path in files:
                release.write(path, str(relative))
        signed(args.out, 'np1cc-install.json', {
            'schema': 1, 'version': version, 'target': 'linux/arm64', 'asset': name,
            'size': archive.stat().st_size, 'sha256': sha(archive.read_bytes()),
        }, key)
    if not sources:
        print(f'NP1CC v{version} bootstrap package created')
        return
    compatible = set()
    delta_sources = set()
    for old in sources:
        previous = old.read_bytes()
        needs_legacy_contract = not args.full_update or bridge
        if previous == binary or needs_legacy_contract and any(value.encode('ascii') not in previous for value in contract.values()):
            parser.error(f'update base must be an earlier NCC build with the same recorder contract: {old.name}')
        digest = sha(previous)
        if digest in compatible:
            parser.error('duplicate update base; specify each binary in only one source group')
        compatible.add(digest)
        if old in args.from_binary:
            delta_sources.add(digest)
    drive_rec = json.loads((ROOT / 'artifacts/recorder-hook/build-info.json').read_text(encoding='utf-8'))
    asset = 'np1cc-update-linux-arm64.gz'
    compressed = gzip.compress(binary, compresslevel=6, mtime=0)
    if len(binary) > 48 << 20 or len(compressed) > 32 << 20:
        parser.error('binary or compressed size exceeds the device updater limit')
    (args.out / asset).write_bytes(compressed)
    manifest = {
        'schema': 1, 'product': 'np1cc', 'target': 'linux/arm64', 'version': version, 'minUpdater': 1,
        'fromSha256': sorted(compatible), 'driveRecSha256': drive_rec['pinnedDriveRecSha256'],
        'hookSha256': contract['hookSha256'], 'injectorSha256': contract['injectorSha256'],
        'asset': asset, 'assetSize': len(compressed), 'assetSha256': sha(compressed),
        'binarySize': len(binary), 'binarySha256': sha(binary),
    }
    if args.plate_from_ref:
        manifest.update(schema=2, minUpdater=2, plate=plate_update(bundle, args.out, args.plate_from_ref))
        updater_upgrade(bundle, args.out, version, key)
        release_notices(args.out, version)
    if args.full_update:
        manifest['full'] = full_update(bundle, args.out, files, args.include_detector)
        transition = json.loads(args.full_transition.read_bytes()) if args.full_transition else {}
        if not isinstance(transition, dict) or transition.keys() - {'firmware', 'data'}:
            parser.error('--full-transition only accepts firmware and data entries')
        if args.next_signing_key:
            next_key = serialization.load_pem_private_key(args.next_signing_key.read_bytes(), password=None)
            if not isinstance(next_key, Ed25519PrivateKey):
                parser.error('expected an Ed25519 successor signing key')
            current_public = key.public_key().public_bytes_raw().hex()
            next_public = next_key.public_key().public_bytes_raw().hex()
            if current_public == next_public:
                parser.error('the successor must differ from the current signing key')
            message = f'np1cc-update-key-v1\0{version}\0{current_public}\0{next_public}'.encode('ascii')
            transition['key'] = {'next': next_public, 'proof': next_key.sign(message).hex()}
        if transition:
            manifest['full']['transition'] = transition
        if handoff or not bridge:
            delta = delta_update(bundle, args.out, manifest['full'], args.from_binary, handoff)
            if delta:
                delta['fromSha256'] = sorted(delta_sources)
                manifest['full']['delta'] = delta
            if handoff and args.from_binary and (not delta or delta['assetSize'] > 32 << 20):
                parser.error('0.9.3 requires a small signed companion delta and complete base bundles')
        if bridge:
            manifest['handoffFull' if handoff else 'bridgeFull'] = manifest.pop('full')
        if len(json.dumps(manifest, indent=2, sort_keys=True).encode() + b'\n') > 64 << 10:
            parser.error('signed manifest exceeds the updater metadata limit')
        release_notices(args.out, version)
    signed(args.out, 'np1cc-update.json', manifest, key)
    print(f'NP1CC v{version} compatible update package created')


if __name__ == '__main__':
    main()
