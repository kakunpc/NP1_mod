"""Shared kana encoder and engine-style training views."""
from pathlib import Path
import random
import sys

import cv2
import numpy as np
import onnx
from onnx import helper
from onnx2torch import convert
import torch
from torch import nn

sys.path.insert(0, str(Path(__file__).resolve().parent))
import plates

KANA = plates.KANA
KANA_RECT = (0.0, 0.45, 0.23, 0.90)
RUNTIME_SIZE = (48, 40)
ANDROID_RECT = (.015, .40, .255, .95)
DEFAULT_ONNX = 'models/plate/ppocrv6s_r5_rec.onnx'
FEATURE = 'p2o.pd_op.transpose.8.0'  # encoder output (N,T,120), input of the CTC projection linear_8


def device(name='auto'):
    if name != 'auto':
        return torch.device(name)
    return torch.device('mps' if torch.backends.mps.is_available() else 'cuda' if torch.cuda.is_available() else 'cpu')


def patched_onnx(path=DEFAULT_ONNX, encoder_only=False):
    """Recognizer ONNX with its three SAME_UPPER 2x2 ops rewritten as explicit Pad, which onnx2torch can convert."""
    model = onnx.load(path)
    if encoder_only:
        model.graph.output.append(helper.make_tensor_value_info(FEATURE, onnx.TensorProto.FLOAT, None))
        model = onnx.utils.Extractor(model).extract_model(['x'], [FEATURE])
    graph = model.graph
    nodes = []
    count = 0
    for node in graph.node:
        attrs = [a for a in node.attribute if a.name == 'auto_pad' and a.s == b'SAME_UPPER']
        if attrs:
            values = {a.name: list(a.ints) for a in node.attribute}
            assert node.op_type in ('Conv', 'MaxPool') and values.get('kernel_shape') == [2, 2] and values.get('strides', [1, 1]) == [1, 1]
            node.attribute.remove(attrs[0])
            out = node.input[0] + '_padded_' + node.name
            pads = helper.make_tensor(out + '_pads', onnx.TensorProto.INT64, [8], [0, 0, 0, 0, 0, 0, 1, 1])
            graph.initializer.append(pads)
            # Zero padding is exact here: the Conv padding is zero and the MaxPool input is a ReLU output (>= 0).
            nodes.append(helper.make_node('Pad', [node.input[0], pads.name], [out], mode='constant'))
            node.input[0] = out
            count += 1
        nodes.append(node)
    assert count == 3, count
    del graph.node[:]
    graph.node.extend(nodes)
    return model


def load_r4_encoder(path=DEFAULT_ONNX):
    """Trainable recognizer encoder (shared by r4 and r5), cut before the CTC projection: (N,3,48,W) -> (N,T,120)."""
    model = convert(patched_onnx(path, encoder_only=True))
    for name, value in list(model.initializers.named_buffers(recurse=False)):
        if value.dtype.is_floating_point and value.ndim and value.numel() > 1000:
            delattr(model.initializers, name)
            model.initializers.register_parameter(name, nn.Parameter(value.clone()))
    return model


def check_r4_parity(path=DEFAULT_ONNX):
    import onnxruntime as ort
    model = patched_onnx(path)
    net = convert(model).eval()
    x = np.random.RandomState(0).uniform(-1, 1, (2, 3, 48, 112)).astype(np.float32)
    session = ort.InferenceSession(model.SerializeToString(), providers=['CPUExecutionProvider'])
    expected = session.run(None, {session.get_inputs()[0].name: x})[0]
    with torch.no_grad():
        actual = net(torch.from_numpy(x)).numpy()
    np.testing.assert_allclose(actual, expected, atol=1e-4, rtol=0)
    return float(np.max(np.abs(actual - expected)))


class KanaNet(nn.Module):
    def __init__(self, path=DEFAULT_ONNX, freeze_encoder=False):
        super().__init__()
        self.enc = load_r4_encoder(path)
        self.freeze_encoder = freeze_encoder
        if freeze_encoder:
            self.enc.requires_grad_(False)
            self.enc.eval()
        self.proj = nn.Sequential(nn.LayerNorm(120), nn.Linear(120, 128), nn.GELU())
        self.fc = nn.Sequential(nn.LayerNorm(256), nn.Dropout(.35), nn.Linear(256, len(KANA)))

    def train(self, mode=True):
        super().train(mode)
        if self.freeze_encoder:
            self.enc.eval()
        return self

    def forward(self, x):
        if self.freeze_encoder:
            with torch.no_grad():
                f = self.enc(x)
        else:
            f = self.enc(x)
        z = self.proj(f.float())
        return self.fc(torch.cat([z.mean(1), z.amax(1)], 1))


class RuntimeKana(nn.Module):
    """Engine field-reader format: NCHW RGB in [0, 1] at RUNTIME_SIZE, 43 logits with a fixed blank first.
    Written with 4-D concatenations only so the TFLite GPU delegate can run the whole graph."""
    def __init__(self, net):
        super().__init__()
        self.net = net
        linear = net.fc[-1]
        self.register_buffer('weight', torch.cat([torch.zeros_like(linear.weight[:1]), linear.weight.detach()]))
        self.register_buffer('bias', torch.cat([torch.full_like(linear.bias[:1], -20.), linear.bias.detach()]))

    @staticmethod
    def preprocess(x):
        x = torch.cat([x[..., :1]] * 24 + [x] + [x[..., -1:]] * 24, 3)
        return torch.nn.functional.pad((x - .5) / .5, (0, 24, 0, 0))

    def forward(self, x):
        z = self.net.proj(self.net.enc(self.preprocess(x)).float()).unsqueeze(1)
        h = self.net.fc[0](torch.cat([z.mean(2, keepdim=True), z.amax(2, keepdim=True)], 3))
        return torch.nn.functional.linear(h, self.weight, self.bias).reshape(-1, len(KANA) + 1)


def order_quad(q):
    q = np.asarray(q, np.float32)
    s, d = q.sum(1), q[:, 1] - q[:, 0]
    return np.float32([q[s.argmin()], q[d.argmin()], q[s.argmax()], q[d.argmax()]])


def plate_width(q):
    q = order_quad(q)
    return float(max(np.linalg.norm(q[1] - q[0]), np.linalg.norm(q[2] - q[3])))


def degrade_scene(img, s, rng):
    f = img.astype(np.float32)
    if s < 1:
        f = cv2.GaussianBlur(f, (0, 0), rng.uniform(0.35, 0.65) / s)
        f = cv2.resize(f, (max(4, int(round(img.shape[1] * s))), max(4, int(round(img.shape[0] * s)))), interpolation=cv2.INTER_AREA)
        if rng.rand() < 0.5:
            length = rng.randint(1, 3)
            f = cv2.filter2D(f, -1, np.full((1, length), 1 / length, np.float32))
    f += rng.normal(0, rng.uniform(1.0, 4.0), f.shape)
    return np.clip(f, 0, 255).astype(np.uint8)


def rect_crop(img, b, r):
    x0, y0, x1, y1 = b
    w, h = x1 - x0, y1 - y0
    pad = int(max(w, h)) + 8
    im = cv2.copyMakeBorder(img, pad, pad, pad, pad, cv2.BORDER_REPLICATE)
    X0, Y0 = int(round(x0 + r[0] * w)) + pad, int(round(y0 + r[1] * h)) + pad
    X1, Y1 = max(int(round(x0 + r[2] * w)) + pad, X0 + 2), max(int(round(y0 + r[3] * h)) + pad, Y0 + 2)
    return im[Y0:Y1, X0:X1]


def jitter_box(q, s, rng, amt=0.03):
    x0, y0 = q[:, 0].min() * s, q[:, 1].min() * s
    x1, y1 = q[:, 0].max() * s, q[:, 1].max() * s
    w, h = x1 - x0, y1 - y0
    return [x0 + rng.normal(0, amt) * w, y0 + rng.normal(0.02, amt) * h, x1 + rng.normal(0, amt) * w, y1 + rng.normal(0, amt) * h]


def pad_kana(c):
    return cv2.copyMakeBorder(c, 0, 0, c.shape[0] // 2, c.shape[0] // 2, cv2.BORDER_REPLICATE)


def kana_view(img, quad, px, rng):
    """Kana crop as the device engine sees it after the plate is observed at width px."""
    s = min(1.0, px / plate_width(quad))
    lr = degrade_scene(img, s, rng)
    return pad_kana(rect_crop(lr, jitter_box(quad, s, rng), KANA_RECT))


def sample_rect(img, box, rect, size, interpolation, border=cv2.BORDER_CONSTANT):
    x0, y0, x1, y1 = box
    h, w = size
    xs = x0 + (rect[0] + (np.arange(w, dtype=np.float32) + .5) * (rect[2] - rect[0]) / w) * (x1 - x0) - .5
    ys = y0 + (rect[1] + (np.arange(h, dtype=np.float32) + .5) * (rect[3] - rect[1]) / h) * (y1 - y0) - .5
    mx, my = np.meshgrid(xs, ys)
    return cv2.remap(img, mx, my, interpolation, borderMode=border, borderValue=(114, 114, 114))


def runtime_view(img, quad, px, rng, rect=KANA_RECT):
    s = min(1.0, px / plate_width(quad))
    lr = degrade_scene(img, s, rng)
    box = jitter_box(quad, s, rng)
    if rng.rand() < .3:
        rect = ANDROID_RECT
    interpolation = cv2.INTER_LINEAR if rng.rand() < .5 else cv2.INTER_NEAREST
    return cv2.cvtColor(sample_rect(lr, box, rect, RUNTIME_SIZE, interpolation), cv2.COLOR_BGR2RGB)


def to_input(im, width=112):
    w = max(8, min(width, int(round(im.shape[1] * 48 / im.shape[0]))))
    x = cv2.resize(im, (w, 48), interpolation=cv2.INTER_LINEAR).astype(np.float32) / 255
    out = np.zeros((3, 48, width), np.float32)
    out[:, :, :w] = ((x - 0.5) / 0.5).transpose(2, 0, 1)
    return out


def load_cache(path, split, allow=None):
    """Kana-labelled rows (image, quad, label, group, row index); allow filters the train split."""
    rows = []
    with np.load(path, allow_pickle=True) as z:
        for i, (encoded, q, target, sp, group) in enumerate(zip(z['crops'], z['quads'], z['targets'], z['splits'], z['groups'])):
            if split is not None and str(sp) != split or split == 'train' and allow is not None and i not in allow:
                continue
            q = order_quad(q)
            label = int(target[4]) - 1
            if plate_width(q) < 12 or np.ptp(q[:, 1]) < 6 or not 0 <= label < len(KANA):
                continue
            img = cv2.imdecode(np.asarray(encoded, np.uint8), cv2.IMREAD_COLOR)
            if img is None:
                raise ValueError(f'Cannot decode image at row {i} in {path}')
            rows.append((img, q, label, str(group), i))
    return rows


def renders(count, seed):
    """Rendered plates with uniform kana, placed and rotated like a detector crop."""
    rng, prng = np.random.RandomState(seed), random.Random(seed)
    rows = []
    for i in range(count):
        txt = plates.random_text(prng)
        txt.kana = prng.choice(KANA)
        pl = cv2.resize(cv2.cvtColor(plates.render(txt, prng, 2.0)[0], cv2.COLOR_RGB2BGR), (240, 120), interpolation=cv2.INTER_AREA)
        canvas = cv2.copyMakeBorder(pl, 60, 60, 60, 60, cv2.BORDER_CONSTANT, value=[int(v) for v in rng.randint(40, 200, 3)])
        q = np.float32([[60, 60], [300, 60], [300, 180], [60, 180]])
        M = cv2.getRotationMatrix2D((180, 120), rng.uniform(-6, 6), 1.0)
        canvas = cv2.warpAffine(canvas, M, (360, 240), borderMode=cv2.BORDER_REPLICATE)
        q = (np.c_[q, np.ones(4)] @ M.T).astype(np.float32)
        rows.append((canvas, q, KANA.index(txt.kana), str(i), i))
    return rows
