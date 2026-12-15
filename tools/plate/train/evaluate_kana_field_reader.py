"""Compare auxiliary kana readers with car-macro paired bootstrap metrics."""
import argparse
import json
from pathlib import Path

import cv2
import numpy as np

from evaluate_kana_encoder import per_car
from kana_encoder import ANDROID_RECT, degrade_scene, jitter_box, load_cache, plate_width, sample_rect


def crop(img, box, rect, shape, engine):
    h, w, channels = shape
    x0, y0, x1, y1 = box
    xs = x0 + (rect[0] + (np.arange(w) + .5) * (rect[2] - rect[0]) / w) * (x1 - x0)
    ys = y0 + (rect[1] + (np.arange(h) + .5) * (rect[3] - rect[1]) / h) * (y1 - y0)
    if engine == 'cpp':
        if channels == 3:
            xx = np.clip(xs.astype(int), 0, img.shape[1] - 1)
            yy = np.clip(ys.astype(int), 0, img.shape[0] - 1)
            return cv2.cvtColor(img[np.ix_(yy, xx)], cv2.COLOR_BGR2RGB).astype(np.float32) / 255
        # NV12 luma is limited-range BT.601; interpolate it before expanding.
        rgb = cv2.cvtColor(img, cv2.COLOR_BGR2RGB).astype(np.float32)
        y = np.floor(16 + (65.481 * rgb[:, :, 0] + 128.553 * rgb[:, :, 1] + 24.966 * rgb[:, :, 2]) / 255 + .5)
        xx, yy = np.meshgrid(np.clip(xs, 0, img.shape[1] - 1.001), np.clip(ys, 0, img.shape[0] - 1.001))
        x, z = xx.astype(int), yy.astype(int)
        ax, ay = xx - x, yy - z
        v = (y[z, x] * (1 - ax) + y[z, x + 1] * ax) * (1 - ay) + (y[z + 1, x] * (1 - ax) + y[z + 1, x + 1] * ax) * ay
        return (np.clip(np.floor((v - 16) * 255 / 219 + .5), 0, 255) / 255).astype(np.float32)[..., None]
    rgb = cv2.cvtColor(sample_rect(img, box, rect, (h, w), cv2.INTER_LINEAR), cv2.COLOR_BGR2RGB).astype(np.float32)
    if channels == 1:
        return ((77 * rgb[:, :, 0] + 150 * rgb[:, :, 1] + 29 * rgb[:, :, 2]) / 65280)[..., None]
    return rgb / 255


def probabilities(interpreter, image):
    inp, out = interpreter.get_input_details()[0], interpreter.get_output_details()[0]
    x = image[None]
    if inp['dtype'] != np.float32:
        scale, zero = inp['quantization']
        limits = np.iinfo(inp['dtype'])
        x = np.clip(np.floor(x / scale + zero + .5), limits.min, limits.max)
    interpreter.set_tensor(inp['index'], x.astype(inp['dtype']))
    interpreter.invoke()
    logits = interpreter.get_tensor(out['index']).reshape(-1).astype(np.float32)
    if out['dtype'] != np.float32:
        scale, zero = out['quantization']
        logits = (logits - zero) * scale
    if len(logits) != 43:
        raise ValueError('Reader must output 43 logits')
    p = np.exp(logits - logits.max())
    return p / p.sum()


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument('--reader', action='append', required=True, metavar='NAME=TFLITE')
    ap.add_argument('--rect', action='append', default=[], metavar='NAME=x0,y0,x1,y1')
    ap.add_argument('--eval', action='append', required=True, metavar='NAME=NPZ')
    ap.add_argument('--px', default='10000,70,45')
    ap.add_argument('--engine', choices=['cpp', 'android'], required=True)
    ap.add_argument('--ref', required=True)
    ap.add_argument('--bootstrap', type=int, default=5000)
    ap.add_argument('--json')
    a = ap.parse_args()
    if a.bootstrap < 1:
        ap.error('bootstrap must be positive')
    readers = dict(spec.split('=', 1) for spec in a.reader)
    rects = {name: tuple(map(float, value.split(','))) for name, value in (s.split('=', 1) for s in a.rect)}
    if a.ref not in readers or any(name not in readers or len(rect) != 4 or rect[0] >= rect[2] or rect[1] >= rect[3] for name, rect in rects.items()):
        ap.error('invalid reference or rect')
    import tensorflow as tf
    nets = {}
    for name, path in readers.items():
        net = tf.lite.Interpreter(model_path=path)
        net.allocate_tensors()
        shape = tuple(net.get_input_details()[0]['shape'])
        if len(shape) != 4 or shape[0] != 1 or shape[3] not in (1, 3):
            ap.error(f'unsupported input shape for {name}: {shape}')
        nets[name] = (net, shape[1:])
    rng = np.random.default_rng(0)
    result = []
    for spec in a.eval:
        dataset, path = spec.split('=', 1)
        rows = load_cache(path, None)
        if not rows:
            ap.error(f'No labelled rows in {dataset}')
        for px in map(int, a.px.split(',')):
            preds = {name: [] for name in readers}
            for img, quad, _, _, index in rows:
                view_rng = np.random.RandomState(17000 + index)
                s = min(1.0, px / plate_width(quad))
                scene = degrade_scene(img, s, view_rng)
                box = jitter_box(quad, s, view_rng)
                for name, (net, shape) in nets.items():
                    rect = rects.get(name, (-.02, .35, .25, 1.03))
                    p = probabilities(net, crop(scene, box, rect, shape, a.engine))
                    if a.engine == 'android' and p[1:].max() < .985:
                        p = (p + probabilities(net, crop(scene, box, ANDROID_RECT, shape, a.engine))) / 2
                    preds[name].append(p[1:])
            y = np.array([r[2] for r in rows])
            groups = np.array([r[3] for r in rows])
            for cut in (.92, .98, .985):
                cars = {name: per_car((np.stack(p), y, groups), cut)[:2] for name, p in preds.items()}
                refkeys, ref = cars[a.ref]
                indices = rng.integers(0, len(refkeys), (a.bootstrap, len(refkeys)))
                for name, (keys, metrics) in cars.items():
                    if keys != refkeys:
                        raise ValueError('Car groups differ across readers')
                    diff = metrics - ref
                    lo, hi = np.percentile(diff[indices].mean(1), [2.5, 97.5], axis=0)
                    row = dict(set=dataset, px=px, reader=name, threshold=cut, cars=len(keys))
                    for j, metric in enumerate(('argmax', 'correct', 'wrong')):
                        row[metric] = float(metrics[:, j].mean())
                        row['delta_' + metric] = float(diff[:, j].mean())
                        row['ci_' + metric] = [float(lo[j]), float(hi[j])]
                    print(json.dumps(row), flush=True)
                    result.append(row)
    if a.json:
        Path(a.json).write_text(json.dumps(dict(engine=a.engine, rows=result), indent=2))


if __name__ == '__main__':
    main()
