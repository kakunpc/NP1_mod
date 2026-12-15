"""Train a kana classifier on local plate caches and rendered plates.

The encoder starts from the r4 encoder inside ppocrv6s_r5_rec.onnx (r5 keeps it unchanged). To build the engine's kana field reader:

  python tools/plate/train/finetune_kana_encoder.py --cache real=DATA/real.npz --crop runtime --out OUT/runtime
  python tools/plate/train/convert_field_reader.py --candidate OUT/runtime --stem kana-reader \
    --heads 1 --classes 43 --simplify --out OUT/ocr-kana.tflite

Then set file, sha256, rect [0, 0.45, 0.23, 0.9], headSizes [43] and soloThreshold under
ocr.fieldReaders.kana in plate-model.json. Images and labels stay out of the repository.
"""
import argparse
from collections import Counter, defaultdict
import json
from pathlib import Path
import time

import numpy as np
import onnxruntime as ort
import torch
from torch import nn
from torch.nn import functional as F

from kana_encoder import DEFAULT_ONNX, KANA, KanaNet, RuntimeKana, device, kana_view, load_cache, plate_width, renders, runtime_view, to_input


def sampling(rows, sources, shares):
    y = np.array([r[2] for r in rows])
    p = np.zeros(len(rows))
    for source, share in shares.items():
        groups = defaultdict(list)
        for i, (s, group) in enumerate(sources):
            if s == source:
                groups[group].append(i)
        if not groups or share == 0:
            continue
        freq = Counter(y[ix[0]] for ix in groups.values())
        indices = []
        for ix in groups.values():
            p[ix] = freq[y[ix[0]]] ** -.5 / len(ix)
            indices.extend(ix)
        p[indices] *= share / p[indices].sum()
    mass = np.bincount(y, weights=p, minlength=len(KANA))
    p /= np.maximum(mass[y], 1e-6) ** .75
    if p.sum() == 0:
        raise ValueError('No labelled rows with a positive source share')
    return y, p / p.sum()


class Probabilities(nn.Module):
    def __init__(self, net):
        super().__init__()
        self.net = net

    def forward(self, x):
        return self.net(x).softmax(1)


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument('--cache', action='append', default=[], metavar='NAME=PATH[:ALLOW_JSON]')
    ap.add_argument('--share', action='append', default=[], metavar='NAME=FLOAT')
    ap.add_argument('--renders', type=int, default=2000)
    ap.add_argument('--seed', type=int, default=0)
    ap.add_argument('--steps', type=int, default=3000)
    ap.add_argument('--batch', type=int, default=48)
    ap.add_argument('--encoder-lr', type=float, default=1e-4)
    ap.add_argument('--head-lr', type=float, default=3e-3)
    ap.add_argument('--freeze-encoder', action='store_true')
    ap.add_argument('--crop', choices=['quad', 'runtime'], default='quad')
    ap.add_argument('--out', required=True)
    ap.add_argument('--onnx', default=DEFAULT_ONNX)
    ap.add_argument('--device', default='auto')
    a = ap.parse_args()
    if a.steps < 1 or a.batch < 1 or a.renders < 0:
        ap.error('steps and batch must be positive and renders nonnegative')
    shares = dict(real=.25, np1=.12, generated=.28, render=.35)
    for spec in a.share:
        name, value = spec.split('=', 1)
        shares[name] = float(value)
    if any(not np.isfinite(v) or v < 0 for v in shares.values()):
        ap.error('shares must be finite and nonnegative')
    rows, sources = [], []
    for cache_id, spec in enumerate(a.cache):
        name, paths = spec.split('=', 1)
        path, sep, allow_path = paths.partition(':')
        allow = set(json.loads(Path(allow_path).read_text())) if sep else None
        part = load_cache(path, 'train', allow)
        rows.extend(part)
        sources.extend((name, (cache_id, r[3])) for r in part)
    part = renders(a.renders, 0)
    rows.extend(part)
    sources.extend(('render', r[3]) for r in part)
    counts = Counter(s for s, _ in sources)
    print('kana-labelled rows:', dict(counts), flush=True)
    y, p = sampling(rows, sources, shares)
    torch.manual_seed(a.seed)
    torch.set_num_threads(4)
    dev = device(a.device)
    rng = np.random.RandomState(1000 + a.seed)
    net = KanaNet(a.onnx, a.freeze_encoder).to(dev).train()
    groups = [dict(params=list(net.proj.parameters()) + list(net.fc.parameters()), lr=a.head_lr)]
    if not a.freeze_encoder:
        groups.append(dict(params=list(net.enc.parameters()), lr=a.encoder_lr, weight_decay=1e-4))
    opt = torch.optim.AdamW(groups)
    sched = torch.optim.lr_scheduler.OneCycleLR(opt, [g['lr'] for g in groups], total_steps=a.steps, pct_start=.1)
    start = time.time()
    for step in range(a.steps):
        idx = rng.choice(len(p), a.batch, p=p)
        views = []
        for i in idx:
            img, quad = rows[i][:2]
            w = plate_width(quad)
            for _ in range(2):
                px = w if rng.rand() < .2 or w < 48 else rng.uniform(min(34, min(150, w)), min(150, w))
                if a.crop == 'runtime':
                    views.append(runtime_view(img, quad, px, rng).transpose(2, 0, 1).astype(np.float32) / 255)
                else:
                    views.append(to_input(kana_view(img, quad, px, rng)))
        x = torch.from_numpy(np.stack(views)).to(dev)
        labels = torch.from_numpy(y[idx]).repeat_interleave(2).to(dev)
        if a.crop == 'runtime':
            x = RuntimeKana.preprocess(x)
        loss = F.cross_entropy(net(x), labels, label_smoothing=.05)
        opt.zero_grad()
        loss.backward()
        opt.step()
        sched.step()
        if step % 100 == 0 or step == a.steps - 1:
            print(f'step {step} loss {loss.item():.4f} {time.time() - start:.0f}s', flush=True)
    out = Path(a.out)
    out.mkdir(parents=True, exist_ok=True)
    net = net.cpu().eval()
    torch.save(net.state_dict(), out / 'model.pt')
    (out / 'config.json').write_text(json.dumps(dict(args=vars(a), kana=KANA, input_shape=[None, 3, 48, 112]), ensure_ascii=False, indent=2))
    model = Probabilities(net).eval()
    x = torch.randn(2, 3, 48, 112)
    with torch.no_grad():
        expected = model(x).numpy()
        torch.onnx.export(model, x, str(out / 'kana_encoder.onnx'), input_names=['x'], output_names=['probs'], dynamic_axes={'x': {0: 'batch'}, 'probs': {0: 'batch'}}, opset_version=17, dynamo=False)
    session = ort.InferenceSession(str(out / 'kana_encoder.onnx'), providers=['CPUExecutionProvider'])
    actual = session.run(None, {'x': x.numpy()})[0]
    np.testing.assert_allclose(actual, expected, atol=1e-4, rtol=0)
    print(f'ONNX parity max abs error: {np.max(np.abs(actual - expected)):.8g}', flush=True)
    if a.crop == 'runtime':
        runtime = RuntimeKana(net).eval()
        sample = torch.zeros(1, 3, 48, 40)
        with torch.no_grad():
            torch.onnx.export(runtime, sample, str(out / 'kana-reader.onnx'), input_names=['image'], output_names=['logits'], opset_version=17, dynamo=False)
        calibration_rng = np.random.RandomState(812)
        calibration = []
        for img, quad, _, _, _ in renders(256, 812):
            px = calibration_rng.uniform(34, 150)
            calibration.append(runtime_view(img, quad, px, calibration_rng).astype(np.float32) / 255)
        np.save(out / 'calibration.npy', np.stack(calibration))


if __name__ == '__main__':
    main()
