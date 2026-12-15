"""Evaluate kana classifiers with car-macro metrics and paired bootstrap."""
import argparse
from collections import defaultdict
import glob
import json
from pathlib import Path

import numpy as np
import torch

from kana_encoder import DEFAULT_ONNX, KanaNet, device, kana_view, load_cache, plate_width, to_input


def inputs(rows, px):
    x = [to_input(kana_view(img, q, min(px, plate_width(q)), np.random.RandomState(17000 + i))).astype(np.float16)
         for img, q, _, _, i in rows]
    return np.stack(x), np.array([r[2] for r in rows]), np.array([r[3] for r in rows])


def threshold(predictions, max_wrong):
    p = np.concatenate([v[0] for v in predictions])
    y = np.concatenate([v[1] for v in predictions])
    conf, ok = p.max(1), p.argmax(1) == y
    best = 1.0
    for t in np.unique(conf)[::-1]:
        if ((conf >= t) & ~ok).mean() <= max_wrong:
            best = float(t)
        else:
            break
    return best


def per_car(data, cut):
    p, y, g = data
    pred, conf = p.argmax(1), p.max(1)
    ok = pred == y
    groups = defaultdict(list)
    for i, group in enumerate(g):
        groups[group].append(i)
    keys = sorted(groups)
    metrics = np.array([[ok[ix].mean(), (ok[ix] & (conf[ix] >= cut)).mean(), ((~ok[ix]) & (conf[ix] >= cut)).mean()] for ix in (groups[k] for k in keys)])
    cls = np.array([np.bincount(y[groups[k]]).argmax() for k in keys])
    order = np.argsort(-conf)
    err = (~ok)[order]
    aurc = float((np.cumsum(err) / np.arange(1, len(err) + 1)).mean())
    return keys, metrics, cls, aurc


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument('--model', action='append', required=True, metavar='NAME=GLOB')
    ap.add_argument('--eval', action='append', required=True, metavar='NAME=NPZ')
    ap.add_argument('--val', required=True)
    ap.add_argument('--px', default='10000,70,45')
    ap.add_argument('--ref', required=True)
    ap.add_argument('--max-wrong', type=float, default=.02)
    ap.add_argument('--bootstrap', type=int, default=5000)
    ap.add_argument('--json', required=True)
    ap.add_argument('--device', default='auto')
    a = ap.parse_args()
    if not 0 <= a.max_wrong <= 1 or a.bootstrap < 1:
        ap.error('max-wrong must be in [0,1] and bootstrap positive')
    widths = [int(v) for v in a.px.split(',')]
    datasets = {}
    for spec in a.eval:
        name, path = spec.split('=', 1)
        rows = load_cache(path, None)
        if not rows:
            ap.error(f'No labelled rows in {name}')
        print(f'{name}: {len(rows)} rows / {len(set(r[3] for r in rows))} groups', flush=True)
        for px in widths:
            datasets[(name, px)] = inputs(rows, px)
    if a.val not in [k[0] for k in datasets]:
        ap.error('validation set not found')
    torch.set_num_threads(4)
    dev = device(a.device)
    predictions = {}
    for spec in a.model:
        name, pattern = spec.split('=', 1)
        paths = sorted(glob.glob(pattern))
        if not paths:
            ap.error(f'No models match {pattern}')
        runs = predictions.setdefault(name, [])
        for path in paths:
            directory = Path(path)
            config = json.loads((directory / 'config.json').read_text())
            onnx_path = config['args'].get('onnx', DEFAULT_ONNX)
            net = KanaNet(onnx_path)
            net.load_state_dict(torch.load(directory / 'model.pt', map_location='cpu', weights_only=True))
            net.to(dev).eval()
            run = {}
            with torch.no_grad():
                for key, (x, y, g) in datasets.items():
                    p = torch.cat([net(torch.from_numpy(x[i:i + 256]).float().to(dev)).softmax(1).cpu() for i in range(0, len(x), 256)]).numpy()
                    run[key] = (p, y, g)
            runs.append(run)
    if a.ref not in predictions:
        ap.error('reference model not found')
    cuts = {name: [threshold([run[(a.val, px)] for px in widths], a.max_wrong) for run in runs] for name, runs in predictions.items()}
    print('thresholds:', cuts, flush=True)
    print('set                  model       argmax  clsrec  correct   wrong    AURC  delta argmax [95% CI]  delta correct [95% CI]')
    rng = np.random.default_rng(0)
    result = []
    for key in datasets:
        if key[0] == a.val:
            continue
        cars = {}
        for name, runs in predictions.items():
            values = [per_car(run[key], cut) for run, cut in zip(runs, cuts[name])]
            keys, _, cls, _ = values[0]
            if any(v[0] != keys for v in values):
                raise ValueError('Car groups differ across runs')
            cars[name] = (keys, np.mean([v[1] for v in values], axis=0), cls, np.mean([v[3] for v in values]))
        refkeys, ref, _, _ = cars[a.ref]
        for name, (keys, m, cls, au) in cars.items():
            if keys != refkeys:
                raise ValueError('Car groups differ across models')
            rec = np.mean([m[cls == k, 0].mean() for k in np.unique(cls)])
            row = dict(set=f'{key[0]}@{key[1]}', model=name, seeds=len(predictions[name]), cars=len(keys), argmax=float(m[:, 0].mean()), class_recall=float(rec), correct=float(m[:, 1].mean()), wrong=float(m[:, 2].mean()), aurc=float(au))
            line = f"{row['set']:20} {name:10} {100*row['argmax']:7.2f} {100*rec:7.2f} {100*row['correct']:8.2f} {100*row['wrong']:7.2f} {100*au:7.2f}"
            if name != a.ref:
                diff = m - ref
                indices = rng.integers(0, len(keys), (a.bootstrap, len(keys)))
                lo, hi = np.percentile(diff[indices].mean(1), [2.5, 97.5], axis=0)
                for j, metric in enumerate(('argmax', 'correct', 'wrong')):
                    row.update({f'd_{metric}': float(diff[:, j].mean()), f'lo_{metric}': float(lo[j]), f'hi_{metric}': float(hi[j])})
                line += f'  {100*diff[:,0].mean():+.2f} [{100*lo[0]:+.2f},{100*hi[0]:+.2f}]  {100*diff[:,1].mean():+.2f} [{100*lo[1]:+.2f},{100*hi[1]:+.2f}]'
            print(line, flush=True)
            result.append(row)
    Path(a.json).write_text(json.dumps(dict(thresholds=cuts, rows=result), indent=2))


if __name__ == '__main__':
    main()
