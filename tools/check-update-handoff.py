"""Check the 0.9.3 handoff with real old updater code and isolated temporary files on Linux."""

import argparse
import json
import os
from pathlib import Path
import subprocess
from tempfile import TemporaryDirectory


ROOT = Path(__file__).resolve().parents[1]


def test(root, probe, temp, env):
    package = root / 'backend/internal/update'
    template = ROOT / 'tools/update-tests' / (probe + '.go.txt')
    overlay = temp / 'overlay.json'
    overlay.write_text(json.dumps({'Replace': {str(package / 'releaseprobe_linux_test.go'): str(template)}}),
                       encoding='utf-8')
    subprocess.run(['go', 'test', '-overlay=' + str(overlay), '-count=1', '-v', '-run', '^' + probe + '$',
                    './internal/update'], cwd=root / 'backend', check=True, env=env)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--release', type=Path, required=True, help='Signed 0.9.3 candidate assets')
    parser.add_argument('--base', type=Path, action='append', default=[],
                        help='Trusted checkout with the original artifacts/ncc bundle (repeatable)')
    parser.add_argument('--full-base', type=Path, action='append', default=[],
                        help='Trusted checkout and original ncc for a full-only source (repeatable)')
    parser.add_argument('--public-key', type=Path, default=ROOT / 'tools/device/official-update.pub')
    args = parser.parse_args()
    bases = [p.resolve(strict=True) for p in args.base]
    full_bases = [p.resolve(strict=True) for p in args.full_base]
    if not bases and not full_bases:
        parser.error('specify at least one --base or --full-base')
    release = args.release.resolve(strict=True)
    key = args.public_key.resolve(strict=True)
    if key.read_bytes().strip() != (release / 'np1cc-update-ed25519.pub').read_bytes().strip():
        parser.error('release public key does not match the trusted input')
    env = dict(os.environ, CHECK_KEY=str(key), CHECK_BASES=os.pathsep.join(map(str, bases)),
               CHECK_FULL_BASES=os.pathsep.join(map(str, full_bases)), CHECK_RELEASE=str(release))
    with TemporaryDirectory() as directory:
        for base in bases + full_bases:
            test(base, 'TestPreviousLauncher', Path(directory), env)
        test(ROOT, 'TestNewHandoff', Path(directory), env)


if __name__ == '__main__':
    main()
