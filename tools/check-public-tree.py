"""Check public source candidates without printing matched private values."""

import argparse
import ipaddress
import json
import re
import subprocess
from pathlib import Path, PurePosixPath


ROOT = Path(__file__).resolve().parents[1]
PUBLIC_DOCS = {
    'docs/android-plate-recorder.md',
    'docs/api-openapi.yaml',
    'docs/architecture.md',
    'docs/development.md',
    'docs/images/dashboard-dark.png',
    'docs/images/dashboard-light.png',
    'docs/installation.md',
    'docs/np1cc-auto-update.md',
    'docs/update-acceptance.md',
    'docs/pics.md',
    'docs/plate-encounter-registration.md',
    'docs/plate-evaluation.md',
    'docs/plate-lowres-evaluation.md',
    'docs/plate-recognition.md',
    'docs/recorder-build.md',
    'docs/recovery.md',
    'docs/releases.md',
    'docs/security.md',
    'docs/usage.md',
}
PRIVATE_SUFFIXES = {
    '.dat', '.dump', '.gpx', '.jks', '.key', '.keystore', '.log', '.mov',
    '.mp4', '.nmea', '.p12', '.pcap', '.pcapng', '.pem', '.pfx', '.so',
}
PRIVATE_REFERENCE = re.compile(
    rb'''docs_private[/\\][^\s`'"<>()|]+|(?<![\w])[A-Za-z]:[/\\][^\s`'"<>()|]+|/(?:home|Users)/[^/\s]+/''', re.I,
)
IPV4 = re.compile(rb'(?<![\d.])(?:\d{1,3}\.){3}\d{1,3}(?![\d.])')
TAILNET_RANGE = ipaddress.IPv4Network('100.64.0.0/10')


def path_issue(path: str) -> str | None:
    parts = PurePosixPath(path.lower()).parts
    name = parts[-1]
    if (set(parts) & {'docs_private', 'tmp'} or name == 'agents.md'
            or parts[0] in {'resources', 'artifacts'} and path not in {'resources/.gitkeep', 'artifacts/.gitkeep'}):
        return 'private path'
    if parts[0] == 'docs' and path not in PUBLIC_DOCS:
        return 'documentation path requires public review'
    if (PurePosixPath(name).suffix in PRIVATE_SUFFIXES or name == '.env' or name.startswith('.env.')):
        return 'private material or unreviewed binary'
    return None


def has_tailnet_address(data: bytes) -> bool:
    for match in IPV4.finditer(data):
        try:
            address = ipaddress.IPv4Address(match.group().decode('ascii'))
        except ipaddress.AddressValueError:
            continue
        if address in TAILNET_RANGE:
            return True
    return False


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--known-private-values', type=Path,
                        help='Ignored local JSON array of individual identifiers or secrets')
    args = parser.parse_args()
    values = []
    if args.known_private_values is not None:
        raw_values = json.loads(args.known_private_values.read_text(encoding='utf-8'))
        if not isinstance(raw_values, list) or not all(isinstance(value, str) and len(value) >= 6 for value in raw_values):
            parser.error('Private values must be a JSON array of strings (at least six characters)')
        values = raw_values
    encoded_values = [value.encode() for value in values]

    entries = subprocess.check_output(
        ['git', 'ls-files', '--cached', '--others', '--exclude-standard', '-z'], cwd=ROOT,
    ).decode().split('\0')
    paths = sorted(set(filter(None, entries)))
    failed = False
    for relative in paths:
        path = ROOT / relative
        reason = path_issue(relative)
        if reason is None and any(value in relative for value in values):
            reason = 'known private value in path'
        if reason is None and path.is_symlink():
            reason = 'unreviewed symbolic link'
        if reason is None and path.is_file():
            documentation = relative == 'README.md' or (relative in PUBLIC_DOCS and path.suffix in {'.md', '.yaml'})
            metadata = relative == 'models/plate/model-manifest.json'
            if documentation or metadata or values:
                data = path.read_bytes()
                if any(value in data for value in encoded_values):
                    reason = 'known private value'
                elif (documentation or metadata) and (PRIVATE_REFERENCE.search(data) or has_tailnet_address(data)):
                    reason = 'private path or device address'
        if reason:
            display_path = relative
            for value in values:
                display_path = display_path.replace(value, '[redacted]')
            print(f'FAIL {display_path}: {reason}')
            failed = True
    if failed:
        return 1
    print(f'PASS: {len(paths)} public source paths checked')
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
