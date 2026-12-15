package jp.np1.platerecorder;

import android.content.res.AssetFileDescriptor;
import android.content.res.AssetManager;
import android.graphics.*;
import android.os.SystemClock;

import org.json.*;
import org.tensorflow.lite.DataType;
import org.tensorflow.lite.Interpreter;
import org.tensorflow.lite.Tensor;

import java.io.*;
import java.nio.*;
import java.nio.channels.FileChannel;
import java.util.*;

/** Both models consume upright pixels from the same viewport shown to the driver. */
final class PlateEngine implements AutoCloseable {
    static final class LexMatch {
        final String text;
        final float likelihood, posterior;

        LexMatch(String text, float likelihood, float posterior) {
            this.text = text;
            this.likelihood = likelihood;
            this.posterior = posterior;
        }
    }

    static final class TextOutput {
        final float[] probabilities;
        final int steps;

        TextOutput(float[] probabilities, int steps) {
            this.probabilities = probabilities;
            this.steps = steps;
        }
    }

    static final class AuxChoice {
        final String text;
        final float confidence;

        AuxChoice(String text, float confidence) {
            this.text = text;
            this.confidence = confidence;
        }
    }

    static final class TopRegion {
        final String text;
        final float score;
        final int views;

        TopRegion(String text, float score, int views) {
            this.text = text;
            this.score = score;
            this.views = views;
        }
    }

    static final class Hit {
        final RectF box;
        final float score;
        String number = "", region = "", classification = "", classificationAux = "", kana = "", kanaAux = "";
        float classificationAuxConfidence, kanaAuxConfidence;
        float confidence;
        boolean regionProof, classificationProof, kanaProof;
        boolean regionText, classificationText, kanaText;

        Hit(RectF box, float score) {
            this.box = box;
            this.score = score;
        }
    }

    static final class Model implements AutoCloseable {
        final Interpreter net;
        final int width, height, channels;
        final Bitmap bitmap;
        final Canvas canvas;
        final int[] pixels;
        final ByteBuffer input, output;
        final Tensor in, out;
        final Paint filter = new Paint(Paint.FILTER_BITMAP_FLAG);

        Model(AssetManager assets, String file) throws IOException {
            try (AssetFileDescriptor fd = assets.openFd(file);
                    FileInputStream stream = new FileInputStream(fd.getFileDescriptor())) {
                net =
                        new Interpreter(
                                stream.getChannel()
                                        .map(
                                                FileChannel.MapMode.READ_ONLY,
                                                fd.getStartOffset(),
                                                fd.getDeclaredLength()),
                                new Interpreter.Options().setNumThreads(3));
            }
            in = net.getInputTensor(0);
            out = net.getOutputTensor(0);
            int[] shape = in.shape();
            width = shape[2];
            height = shape[1];
            channels = shape[3];
            bitmap = Bitmap.createBitmap(width, height, Bitmap.Config.ARGB_8888);
            canvas = new Canvas(bitmap);
            pixels = new int[width * height];
            input = ByteBuffer.allocateDirect(in.numBytes()).order(ByteOrder.nativeOrder());
            output = ByteBuffer.allocateDirect(out.numBytes()).order(ByteOrder.nativeOrder());
        }

        void run(Bitmap frame, RectF dest) {
            canvas.drawColor(0xff727272);
            canvas.drawBitmap(frame, null, dest, filter);
            bitmap.getPixels(pixels, 0, width, 0, 0, width, height);
            boolean floats = in.dataType() == DataType.FLOAT32;
            float scale = in.quantizationParams().getScale();
            int zero = in.quantizationParams().getZeroPoint();
            input.clear();
            for (int pixel : pixels) {
                int r = (pixel >> 16) & 255, g = (pixel >> 8) & 255, b = pixel & 255;
                if (channels == 1) put((77 * r + 150 * g + 29 * b) / 65280f, floats, scale, zero);
                else {
                    put(r / 255f, floats, scale, zero);
                    put(g / 255f, floats, scale, zero);
                    put(b / 255f, floats, scale, zero);
                }
            }
            input.rewind();
            output.clear();
            net.run(input, output);
        }

        void put(float v, boolean floats, float scale, int zero) {
            if (floats) input.putFloat(v);
            else input.put((byte) (Math.round(v / scale) + zero));
        }

        float value(int i) {
            if (out.dataType() == DataType.FLOAT32) return output.getFloat(4 * i);
            int v = output.get(i);
            if (out.dataType() == DataType.UINT8) v &= 255;
            return (v - out.quantizationParams().getZeroPoint())
                    * out.quantizationParams().getScale();
        }

        public void close() {
            net.close();
            bitmap.recycle();
        }
    }

    private static final java.util.regex.Pattern CLASS_SUFFIX =
            java.util.regex.Pattern.compile("[^0-9A-Z]{0,4}([0-9][0-9ACFHKLMPXY]{2})");
    private final Model detector, reader, textReader, kanaReader, classificationReader;
    private final JSONArray dictionary;
    private final Set<String> regions = new HashSet<>(), designators = new HashSet<>();
    private final List<String> regionNames = new ArrayList<>();
    private final JSONArray heads;
    private final RectF kanaReaderRect, classificationReaderRect;
    private final float kanaSolo;
    long detectMs, ocrMs;

    PlateEngine(AssetManager assets) throws Exception {
        JSONObject config;
        try (InputStream in = assets.open("plate-model.json");
                Scanner scanner = new Scanner(in, "UTF-8").useDelimiter("\\A")) {
            config = new JSONObject(scanner.next());
            heads = config.getJSONObject("ocr").getJSONArray("heads");
        }
        try (InputStream in = assets.open("ppocrv5_r2-dictionary.json");
                Scanner scanner = new Scanner(in, "UTF-8").useDelimiter("\\A")) {
            dictionary = new JSONArray(scanner.next());
        }
        for (int i = 0; i < heads.length(); i++) {
            JSONObject head = heads.getJSONObject(i);
            Set<String> values;
            switch (head.getString("field")) {
                case "region":
                    values = regions;
                    break;
                case "kana":
                    values = designators;
                    break;
                default:
                    continue;
            }
            JSONArray labels = head.getJSONArray("labels");
            for (int j = 0; j < labels.length(); j++) values.add(labels.getString(j));
        }
        regions.remove("");
        regionNames.addAll(regions);
        regionNames.sort((a, b) -> Integer.compare(b.length(), a.length()));
        for (char letter : "ABEKMTYH".toCharArray()) designators.add(String.valueOf(letter));
        textReader = new Model(assets, "ppocrv6s_r4_w128.tflite");
        detector = new Model(assets, "detector.tflite");
        reader = new Model(assets, "ocr.tflite");
        JSONObject fieldReaders = config.getJSONObject("ocr").getJSONObject("fieldReaders");
        JSONObject kanaSpec = fieldReaders.getJSONObject("kana");
        JSONObject classificationSpec = fieldReaders.getJSONObject("classification");
        kanaReader = new Model(assets, kanaSpec.getString("file"));
        classificationReader = new Model(assets, classificationSpec.getString("file"));
        kanaReaderRect = rect(kanaSpec.getJSONArray("rect"));
        kanaSolo = (float) kanaSpec.optDouble("soloThreshold", .985);
        classificationReaderRect = rect(classificationSpec.getJSONArray("rect"));
    }

    private static RectF rect(JSONArray values) throws JSONException {
        return new RectF(
                (float) values.getDouble(0),
                (float) values.getDouble(1),
                (float) values.getDouble(2),
                (float) values.getDouble(3));
    }

    static float iou(RectF a, RectF b) {
        float intersect =
                Math.max(0, Math.min(a.right, b.right) - Math.max(a.left, b.left))
                        * Math.max(0, Math.min(a.bottom, b.bottom) - Math.max(a.top, b.top));
        return intersect / (a.width() * a.height() + b.width() * b.height() - intersect);
    }

    List<Hit> analyze(Bitmap frame) throws JSONException {
        long start = SystemClock.elapsedRealtime();
        float w = frame.getWidth(), h = frame.getHeight();
        float scale = Math.min(detector.width / w, detector.height / h);
        float dx = (detector.width - w * scale) / 2, dy = (detector.height - h * scale) / 2;
        detector.run(frame, new RectF(dx, dy, dx + w * scale, dy + h * scale));
        int[] dims = detector.out.shape();
        boolean planar = dims[1] < dims[2];
        int cols = Math.min(dims[1], dims[2]), count = Math.max(dims[1], dims[2]);
        ArrayList<Hit> proposals = new ArrayList<>(), kept = new ArrayList<>();
        for (int j = 0; j < count; j++) {
            float score = 0;
            for (int k = 4; k < cols; k++)
                score = Math.max(score, detector.value(planar ? k * count + j : j * cols + k));
            if (score < .25f) continue;
            float[] coords = new float[4];
            for (int k = 0; k < 4; k++)
                coords[k] = detector.value(planar ? k * count + j : j * cols + k);
            boolean normalized = Math.max(coords[0], coords[1]) <= 1.5f;
            float sx = normalized ? detector.width : 1, sy = normalized ? detector.height : 1;
            float cx = (coords[0] * sx - dx) / scale, cy = (coords[1] * sy - dy) / scale;
            float hw = coords[2] * sx / scale / 2, hh = coords[3] * sy / scale / 2;
            RectF box = new RectF((cx - hw) / w, (cy - hh) / h, (cx + hw) / w, (cy + hh) / h);
            if (box.intersect(0, 0, 1, 1) && box.width() * w >= 20 && box.height() * h >= 8)
                proposals.add(new Hit(box, score));
        }
        proposals.sort((a, b) -> Float.compare(b.score, a.score));
        for (Hit hit : proposals) {
            boolean overlap = false;
            for (Hit other : kept)
                if (iou(hit.box, other.box) > .45f) {
                    overlap = true;
                    break;
                }
            if (!overlap) kept.add(hit);
            if (kept.size() == 4) break;
        }
        long middle = SystemClock.elapsedRealtime();
        for (Hit hit : kept) read(frame, hit);
        detectMs = middle - start;
        ocrMs = SystemClock.elapsedRealtime() - middle;
        return kept;
    }

    private void read(Bitmap frame, Hit hit) throws JSONException {
        readPrimary(frame, hit, .06f);
        // The primary reader is trained with distance degradation below this
        // size. Retry every detector-qualified plate instead of abandoning a
        // clear but small plate after the first crop margin.
        if (hit.number.isEmpty() && hit.box.width() * frame.getWidth() >= 24) {
            Hit retry = new Hit(hit.box, hit.score);
            readPrimary(frame, retry, .10f);
            if (!retry.number.isEmpty() && retry.confidence >= .72f) {
                hit.number = retry.number;
                hit.confidence = retry.confidence;
                if (hit.region.isEmpty()) hit.region = retry.region;
                if (hit.classification.isEmpty()) hit.classification = retry.classification;
                if (hit.kana.isEmpty()) hit.kana = retry.kana;
            }
        }
        readDetails(frame, hit);
    }

    private void readPrimary(Bitmap frame, Hit hit, float margin) throws JSONException {
        RectF crop = new RectF(hit.box);
        crop.inset(-margin * crop.width(), -margin * crop.height());
        crop.intersect(0, 0, 1, 1);
        float sx = reader.width / crop.width(), sy = reader.height / crop.height();
        reader.run(
                frame,
                new RectF(
                        -crop.left * sx,
                        -crop.top * sy,
                        (1 - crop.left) * sx,
                        (1 - crop.top) * sy));
        int offset = 0;
        float serialConfidence = 1;
        StringBuilder serial = new StringBuilder(), classification = new StringBuilder();
        boolean validClass = true, validSerial = true;
        for (int j = 0; j < heads.length(); j++) {
            JSONObject head = heads.getJSONObject(j);
            JSONArray labels = head.getJSONArray("labels");
            int best = 0;
            float max = reader.value(offset);
            for (int i = 1; i < labels.length(); i++)
                if (reader.value(offset + i) > max) {
                    best = i;
                    max = reader.value(offset + i);
                }
            double sum = 0;
            for (int i = 0; i < labels.length(); i++)
                sum += Math.exp(reader.value(offset + i) - max);
            float probability = (float) (1 / sum);
            String label = labels.getString(best);
            switch (head.getString("field")) {
                case "number":
                    if (probability < .65f || (label.isEmpty() && serial.length() > 0))
                        validSerial = false;
                    serial.append(label);
                    serialConfidence = Math.min(serialConfidence, probability);
                    break;
                case "class":
                    validClass &= probability >= .75f;
                    classification.append(label);
                    break;
                case "region":
                    if (probability >= .75f) hit.region = label;
                    break;
                case "kana":
                    if (probability >= .75f) hit.kana = label;
                    break;
            }
            offset += labels.length();
        }
        if (validSerial && serial.toString().matches("[1-9][0-9]{0,3}"))
            hit.number = serial.toString();
        hit.classification = validClass ? classification.toString() : "";
        hit.confidence = serialConfidence;
    }

    private void readDetails(Bitmap frame, Hit hit) throws JSONException {
        // A track may already have a stable main number while this particular
        // exposure loses one digit.  The upper row and designator are still
        // useful, so read them on a sufficiently large, reliable detection.
        // Auxiliary readers are trained down to 38 px. Keep a small safety
        // margin, but do not wait for 55 px while an approaching vehicle may
        // already expose a stable upper row or designator.
        if (hit.box.width() * frame.getWidth() >= 45
                && (!hit.number.isEmpty() || hit.score >= .40f)) {
            String primaryRegion = hit.region;
            String primaryClass = hit.classification;
            String primaryKana = hit.kana;
            AuxChoice trainedKana = readAuxKana(frame, hit.box);
            AuxChoice trainedClass = readAuxClassification(frame, hit.box);
            TopRegion alignedRegion = readTopRegion(frame, hit.box);
            String top = readText(frame, hit.box, .01f, -.02f, .99f, .43f);
            String[] topFields = parseTop(top);
            if (!topFields[0].isEmpty()) {
                hit.region = topFields[0];
                hit.regionText = true;
                hit.regionProof = hit.region.equals(primaryRegion);
            }
            if (!topFields[1].isEmpty()) {
                hit.classification = topFields[1];
                hit.classificationText = true;
                hit.classificationProof = hit.classification.equals(primaryClass);
            }
            if ((!topFields[0].isEmpty() && !hit.regionProof)
                    || (!topFields[1].isEmpty() && !hit.classificationProof)) {
                String[] alternate = parseTop(readText(frame, hit.box, .03f, -.05f, .97f, .47f));
                hit.regionProof =
                        hit.regionProof
                                || !topFields[0].isEmpty()
                                        && topFields[0].equals(alternate[0]);
                hit.classificationProof =
                        hit.classificationProof
                                || !topFields[1].isEmpty()
                                        && topFields[1].equals(alternate[1]);
            }
            if (hit.region.isEmpty() || !hit.regionProof) {
                LexMatch[] regionReads = {
                    readLexicon(frame, hit.box, .194f, 0, .519f, .325f, regionNames),
                    readLexicon(frame, hit.box, .15f, 0, .53f, .37f, regionNames),
                    readLexicon(frame, hit.box, .12f, 0, .56f, .42f, regionNames)
                };
                Map<String, Integer> regionVotes = new HashMap<>();
                LexMatch first = regionReads[0];
                for (LexMatch candidate : regionReads) {
                    if (candidate.posterior >= .90f && candidate.likelihood >= .60f)
                        regionVotes.put(
                                candidate.text,
                                regionVotes.getOrDefault(candidate.text, 0) + 1);
                    if (candidate.likelihood > first.likelihood) first = candidate;
                }
                boolean repeated = regionVotes.getOrDefault(first.text, 0) >= 2;
                boolean singleStrong =
                        !first.text.isEmpty()
                                && first.posterior >= .98f
                                && first.likelihood >= .78f;
                if (repeated || singleStrong) {
                    String previous = hit.region;
                    hit.region = first.text;
                    hit.regionText = true;
                    hit.regionProof =
                            repeated
                                    || first.text.equals(primaryRegion)
                                    || first.text.equals(previous);
                }
            }
            if (!alignedRegion.text.isEmpty()
                    && hit.classificationText
                    && !hit.classification.isEmpty()
                    && (hit.region.isEmpty()
                            || hit.region.equals(alignedRegion.text)
                            || primaryRegion.equals(alignedRegion.text))) {
                hit.region = alignedRegion.text;
                hit.regionText = true;
                hit.regionProof = hit.regionProof || alignedRegion.views >= 2;
            }
            String mark = readText(frame, hit.box, 0, .44f, .24f, .91f);
            LexMatch kanaFirst =
                    readLexicon(frame, hit.box, 0, .44f, .24f, .91f, designators);
            LexMatch kanaSecond =
                    readLexicon(frame, hit.box, .015f, .40f, .255f, .95f, designators);
            boolean kanaRepeated =
                    !kanaFirst.text.isEmpty()
                            && kanaFirst.text.equals(kanaSecond.text)
                            && kanaFirst.posterior >= .90f
                            && kanaSecond.posterior >= .90f
                            && kanaFirst.likelihood >= .60f
                            && kanaSecond.likelihood >= .60f;
            if (kanaRepeated
                    || kanaFirst.posterior >= .98f && kanaFirst.likelihood >= .82f) {
                mark = kanaFirst.text;
            }
            if (designators.contains(mark) && !mark.isEmpty()) {
                hit.kana = mark;
                hit.kanaText = true;
                hit.kanaProof = kanaRepeated || mark.equals(primaryKana);
                if (!hit.kanaProof)
                    hit.kanaProof =
                            mark.equals(readText(frame, hit.box, .015f, .40f, .255f, .95f));
            }
            // The compact readers use separate crops and training targets.
            // A very strong class read may cast an unproven vote when the
            // other readers abstain; Tracker still requires the same value in
            // multiple exposures.  It never replaces a non-empty field.
            if (hit.classification.isEmpty()
                    && !trainedClass.text.isEmpty()
                    && trainedClass.confidence >= .96f) {
                hit.classification = trainedClass.text;
            }
            // Photo-validation precision is 82%+ at 0.80. Keep direct
            // per-frame filling at 0.96 above; this weaker channel is only a
            // temporal vote and Tracker requires the same value 3 times.
            hit.classificationAuxConfidence = trainedClass.confidence;
            hit.kanaAuxConfidence = trainedKana.confidence;
            if (!trainedClass.text.isEmpty() && trainedClass.confidence >= .45f)
                hit.classificationAux = trainedClass.text;
            if (!trainedKana.text.isEmpty() && trainedKana.confidence >= kanaSolo)
                hit.kanaAux = trainedKana.text;
            if (!trainedKana.text.isEmpty()
                    && trainedKana.confidence >= .92f
                    && trainedKana.text.equals(hit.kana)
                    && (trainedKana.text.equals(primaryKana) || hit.kanaText)) {
                hit.kanaProof = true;
            }
            if (!trainedClass.text.isEmpty()
                    && trainedClass.confidence >= .92f
                    && trainedClass.text.equals(hit.classification)
                    && (trainedClass.text.equals(primaryClass) || hit.classificationText)) {
                hit.classificationProof = true;
            }
        }
    }

    private TopRegion readTopRegion(Bitmap frame, RectF box) throws JSONException {
        float[][] rects = {{.02f, -.02f, .98f, .40f}, {.05f, 0, .95f, .37f}};
        Map<String, List<Integer>> ids = new HashMap<>();
        for (int i = 1; i < dictionary.length(); i++) {
            String token = dictionary.getString(i);
            if (token.codePointCount(0, token.length()) == 1)
                ids.computeIfAbsent(canonical(token), key -> new ArrayList<>()).add(i);
        }
        double[] total = new double[regionNames.size()];
        int withRegion = 0;
        for (float[] rect : rects) {
            TextOutput output = runText(frame, box, rect[0], rect[1], rect[2], rect[3]);
            List<float[]> vectors = new ArrayList<>();
            int previous = 0;
            for (int step = 0; step < output.steps; step++) {
                int offset = step * dictionary.length(), best = 0;
                for (int i = 1; i < dictionary.length(); i++)
                    if (output.probabilities[offset + i]
                            > output.probabilities[offset + best]) best = i;
                if (best != 0 && best != previous) {
                    String token = canonical(dictionary.getString(best));
                    if (token.matches("[0-9ACFHKLMPXY]")) break;
                    vectors.add(
                            Arrays.copyOfRange(
                                    output.probabilities,
                                    offset,
                                    offset + dictionary.length()));
                } else if (best != 0 && !vectors.isEmpty()) {
                    float[] values = vectors.get(vectors.size() - 1);
                    for (int i = 0; i < values.length; i++)
                        values[i] = Math.max(values[i], output.probabilities[offset + i]);
                }
                previous = best;
            }
            if (vectors.isEmpty()) continue;
            withRegion++;
            for (int i = 0; i < regionNames.size(); i++)
                total[i] += alignRegion(vectors, regionNames.get(i), ids);
        }
        // Android runs the fixed-width recognizer on two views.  Unlike the
        // desktop recognizer it has no wider fallback model here, so require
        // both views before a dictionary-aligned region may fill a field.
        if (withRegion < 2) return new TopRegion("", 0, withRegion);
        int best = 0;
        for (int i = 1; i < total.length; i++) if (total[i] < total[best]) best = i;
        double normalizer = 0;
        for (double value : total) normalizer += Math.exp(-(value - total[best]));
        String selected = regionNames.get(best);
        int length = selected.codePointCount(0, selected.length());
        double posterior = 1 / normalizer;
        double meanCost = total[best] / withRegion;
        if (meanCost > 4 * length || posterior < .90) return new TopRegion("", 0, withRegion);
        float likelihood = (float) Math.exp(-meanCost / length);
        float score = (float) Math.min(posterior, likelihood);
        return new TopRegion(selected, score, withRegion);
    }

    private static double alignRegion(
            List<float[]> observed, String target, Map<String, List<Integer>> ids) {
        List<String> tokens = new ArrayList<>();
        target.codePoints()
                .forEach(cp -> tokens.add(canonical(new String(Character.toChars(cp)))));
        double[] previous = new double[tokens.size() + 1];
        double[] current = new double[tokens.size() + 1];
        for (int j = 0; j <= tokens.size(); j++) previous[j] = 4. * j;
        for (int i = 1; i <= observed.size(); i++) {
            current[0] = 4. * i;
            for (int j = 1; j <= tokens.size(); j++) {
                double probability = 0;
                List<Integer> indices = ids.get(tokens.get(j - 1));
                if (indices != null) for (int index : indices) probability += observed.get(i - 1)[index];
                double substitution = -Math.log(Math.max(1e-30, probability));
                current[j] =
                        Math.min(
                                previous[j - 1] + substitution,
                                Math.min(previous[j] + 4, current[j - 1] + 4));
            }
            double[] swap = previous;
            previous = current;
            current = swap;
        }
        return previous[tokens.size()];
    }

    private static String canonical(String token) {
        switch (token) {
            case "户":
                return "戸";
            case "宫":
                return "宮";
            case "滨":
            case "濱":
                return "浜";
            case "广":
                return "広";
            case "岛":
                return "島";
            case "长":
                return "長";
            case "泽":
                return "沢";
            case "冈":
                return "岡";
            case "丰":
                return "豊";
            case "习":
                return "習";
            case "仓":
                return "倉";
            case "贺":
                return "賀";
            case "爱":
                return "愛";
            case "张":
                return "張";
            default:
                if (token.length() == 1) {
                    char value = token.charAt(0);
                    if (value >= 0xff01 && value <= 0xff5e)
                        return String.valueOf((char) (value - 0xfee0));
                }
                return token;
        }
    }

    private void runAux(Model model, Bitmap frame, RectF box, RectF relative) {
        RectF crop =
                new RectF(
                        box.left + relative.left * box.width(),
                        box.top + relative.top * box.height(),
                        box.left + relative.right * box.width(),
                        box.top + relative.bottom * box.height());
        float sx = model.width / crop.width(), sy = model.height / crop.height();
        model.run(
                frame,
                new RectF(
                        -crop.left * sx,
                        -crop.top * sy,
                        (1 - crop.left) * sx,
                        (1 - crop.top) * sy));
    }

    private float[] probabilities(Model model, int offset, int count) {
        float maximum = model.value(offset);
        for (int i = 1; i < count; i++) maximum = Math.max(maximum, model.value(offset + i));
        float sum = 0;
        float[] result = new float[count];
        for (int i = 0; i < count; i++) {
            result[i] = (float) Math.exp(model.value(offset + i) - maximum);
            sum += result[i];
        }
        for (int i = 0; i < count; i++) result[i] /= sum;
        return result;
    }

    private AuxChoice readAuxKana(Bitmap frame, RectF box) throws JSONException {
        JSONArray labels = heads.getJSONObject(4).getJSONArray("labels");
        float[] values = auxProbabilities(kanaReader, frame, box, kanaReaderRect, labels.length());
        AuxChoice first = chooseKana(labels, values);
        if (first.confidence >= kanaSolo) return first;
        float[] alternate =
                auxProbabilities(
                        kanaReader,
                        frame,
                        box,
                        new RectF(.015f, .40f, .255f, .95f),
                        labels.length());
        for (int i = 0; i < values.length; i++) values[i] = (values[i] + alternate[i]) / 2;
        return chooseKana(labels, values);
    }

    private AuxChoice chooseKana(JSONArray labels, float[] values) throws JSONException {
        int best = -1;
        for (int i = 1; i < labels.length(); i++)
            if (designators.contains(labels.getString(i))
                    && (best < 0 || values[i] > values[best])) best = i;
        return best < 0
                ? new AuxChoice("", 0)
                : new AuxChoice(labels.getString(best), values[best]);
    }

    private AuxChoice readAuxClassification(Bitmap frame, RectF box) throws JSONException {
        float[][] values =
                classificationProbabilities(frame, box, classificationReaderRect);
        AuxChoice first = chooseClassification(values);
        if (first.confidence >= .96f) return first;
        float[][] alternate =
                classificationProbabilities(
                        frame, box, new RectF(.45f, -.06f, .98f, .47f));
        for (int i = 0; i < values.length; i++)
            for (int j = 0; j < values[i].length; j++)
                values[i][j] = (values[i][j] + alternate[i][j]) / 2;
        return chooseClassification(values);
    }

    private float[] auxProbabilities(
            Model model, Bitmap frame, RectF box, RectF relative, int count) {
        runAux(model, frame, box, relative);
        return probabilities(model, 0, count);
    }

    private float[][] classificationProbabilities(Bitmap frame, RectF box, RectF relative)
            throws JSONException {
        runAux(classificationReader, frame, box, relative);
        float[][] values = new float[3][];
        int offset = 0;
        for (int i = 0; i < 3; i++) {
            JSONArray labels = heads.getJSONObject(i + 1).getJSONArray("labels");
            values[i] = probabilities(classificationReader, offset, labels.length());
            offset += labels.length();
        }
        return values;
    }

    private AuxChoice chooseClassification(float[][] values) throws JSONException {
        JSONArray[] labels = new JSONArray[3];
        for (int i = 0; i < 3; i++)
            labels[i] = heads.getJSONObject(i + 1).getJSONArray("labels");
        String bestText = "";
        float bestConfidence = 0;
        double bestScore = Double.NEGATIVE_INFINITY;
        for (int length = 1; length <= 3; length++) {
            StringBuilder text = new StringBuilder();
            float confidence = 1;
            double score = 0;
            for (int position = 0; position < 3; position++) {
                int selected = 0;
                if (position < length) {
                    selected = 1;
                    for (int j = 2; j < labels[position].length(); j++) {
                        String label = labels[position].getString(j);
                        boolean allowed =
                                label.matches("[0-9]")
                                        || (length == 3
                                                && position > 0
                                                && label.matches("[ACFHKLMPXY]"));
                        if (allowed && values[position][j] > values[position][selected]) selected = j;
                    }
                    text.append(labels[position].getString(selected));
                }
                float probability = values[position][selected];
                confidence = Math.min(confidence, probability);
                score += Math.log(Math.max(1e-30f, probability));
            }
            if (text.toString().matches("[0-9][0-9ACFHKLMPXY]{0,2}") && score > bestScore) {
                bestText = text.toString();
                bestConfidence = confidence;
                bestScore = score;
            }
        }
        return new AuxChoice(bestText, bestConfidence);
    }

    private String[] parseTop(String top) {
        String regionValue = "", classValue = "";
        for (String region : regionNames) {
            if (!top.startsWith(region)) continue;
            String tail = top.substring(region.length());
            if (tail.isEmpty() || tail.matches("[0-9?][0-9ACFHKLMPXY?]{0,2}")) {
                regionValue = region;
                if (!tail.isEmpty() && !tail.contains("?")) classValue = tail;
                break;
            }
        }
        if (classValue.isEmpty()) {
            java.util.regex.Matcher suffix = CLASS_SUFFIX.matcher(top);
            if (suffix.matches()) classValue = suffix.group(1);
        }
        return new String[] {regionValue, classValue};
    }

    // Preserve the crop's aspect ratio, pad on the right with normalized zero
    // and collapse CTC repeats before checking the plate vocabulary.
    private String readText(Bitmap frame, RectF box, float l, float t, float r, float b)
            throws JSONException {
        TextOutput output = runText(frame, box, l, t, r, b);
        float[] probabilities = output.probabilities;
        int labels = dictionary.length(), steps = output.steps;
        StringBuilder text = new StringBuilder();
        int previous = 0;
        float peak = 0;
        for (int step = 0; step <= steps; step++) {
            int best = 0, offset = step * labels;
            float score = 0;
            if (step < steps) {
                score = probabilities[offset];
                for (int i = 1; i < labels; i++) {
                    float value = probabilities[offset + i];
                    if (value > score) {
                        best = i;
                        score = value;
                    }
                }
            }
            if (previous != best && previous != 0) {
                text.append(peak < .88f ? "?" : dictionary.getString(previous));
            }
            peak = previous == best ? Math.max(peak, score) : score;
            previous = best;
        }
        return java.text.Normalizer.normalize(text, java.text.Normalizer.Form.NFKC)
                .replace(" ", "");
    }

    private TextOutput runText(Bitmap frame, RectF box, float l, float t, float r, float b) {
        Model m = textReader;
        float x = (box.left + l * box.width()) * frame.getWidth();
        float y = (box.top + t * box.height()) * frame.getHeight();
        float w = (r - l) * box.width() * frame.getWidth();
        float h = (b - t) * box.height() * frame.getHeight();
        int used = Math.max(8, Math.min(m.width, Math.round(m.height * w / h)));
        m.canvas.drawColor(0xff808080);
        float sx = used / w, sy = m.height / h;
        m.canvas.save();
        m.canvas.clipRect(0, 0, used, m.height);
        m.canvas.drawBitmap(
                frame,
                null,
                new RectF(
                        -x * sx,
                        -y * sy,
                        (frame.getWidth() - x) * sx,
                        (frame.getHeight() - y) * sy),
                m.filter);
        m.canvas.restore();
        m.bitmap.getPixels(m.pixels, 0, m.width, 0, 0, m.width, m.height);
        m.input.clear();
        for (int i = 0; i < m.pixels.length; i++) {
            int pixel = m.pixels[i];
            for (int shift = 16; shift >= 0; shift -= 8)
                m.input.putFloat(i % m.width < used ? ((pixel >> shift) & 255) / 127.5f - 1f : 0f);
        }
        m.input.rewind();
        m.output.clear();
        m.net.run(m.input, m.output);
        m.output.rewind();
        java.nio.FloatBuffer probabilities = m.output.asFloatBuffer();
        int labels = dictionary.length(), steps = probabilities.capacity() / labels;
        float[] values = new float[probabilities.capacity()];
        probabilities.get(values);
        return new TextOutput(values, steps);
    }

    private LexMatch readLexicon(
            Bitmap frame,
            RectF box,
            float l,
            float t,
            float r,
            float b,
            Collection<String> vocabulary)
            throws JSONException {
        return scoreLexicon(runText(frame, box, l, t, r, b), dictionary, vocabulary);
    }

    static LexMatch scoreLexicon(
            TextOutput output, JSONArray dictionary, Collection<String> vocabulary)
            throws JSONException {
        Map<String, List<Integer>> ids = new HashMap<>();
        for (int i = 1; i < dictionary.length(); i++) {
            String token =
                    java.text.Normalizer.normalize(
                            dictionary.getString(i), java.text.Normalizer.Form.NFKC);
            if (token.codePointCount(0, token.length()) == 1)
                ids.computeIfAbsent(token, ignored -> new ArrayList<>()).add(i);
        }
        double best = Double.NEGATIVE_INFINITY, total = Double.NEGATIVE_INFINITY;
        String selected = "";
        int selectedLength = 0;
        for (String word : vocabulary) {
            if (word.isEmpty()) continue;
            List<String> tokens = new ArrayList<>();
            for (int at = 0; at < word.length(); ) {
                int codePoint = word.codePointAt(at);
                tokens.add(new String(Character.toChars(codePoint)));
                at += Character.charCount(codePoint);
            }
            boolean known = true;
            for (String token : tokens) known &= ids.containsKey(token);
            if (!known) continue;
            double probability = ctcWord(output, ids, tokens, dictionary.length());
            total = logAdd(total, probability);
            if (probability > best) {
                best = probability;
                selected = word;
                selectedLength = tokens.size();
            }
        }
        if (selected.isEmpty()) return new LexMatch("", 0, 0);
        return new LexMatch(
                selected,
                (float) Math.exp(best / Math.max(1, selectedLength)),
                (float) Math.exp(best - total));
    }

    private static double ctcWord(
            TextOutput output,
            Map<String, List<Integer>> ids,
            List<String> tokens,
            int labels) {
        int states = 2 * tokens.size() + 1;
        double[] previous = new double[states], next = new double[states];
        Arrays.fill(previous, Double.NEGATIVE_INFINITY);
        previous[0] = logProbability(output.probabilities[0]);
        previous[1] = emission(output, ids.get(tokens.get(0)), labels, 0);
        for (int step = 1; step < output.steps; step++) {
            Arrays.fill(next, Double.NEGATIVE_INFINITY);
            for (int state = 0; state < states; state++) {
                boolean blank = state % 2 == 0;
                double value = previous[state];
                if (state > 0) value = logAdd(value, previous[state - 1]);
                if (!blank && state > 1) {
                    String token = tokens.get(state / 2);
                    String prior = tokens.get(state / 2 - 1);
                    if (!token.equals(prior)) value = logAdd(value, previous[state - 2]);
                }
                double emit =
                        blank
                                ? logProbability(output.probabilities[step * labels])
                                : emission(output, ids.get(tokens.get(state / 2)), labels, step);
                next[state] = value + emit;
            }
            double[] swap = previous;
            previous = next;
            next = swap;
        }
        return logAdd(previous[states - 1], previous[states - 2]);
    }

    private static double emission(TextOutput output, List<Integer> ids, int labels, int step) {
        double sum = 0;
        for (int id : ids) sum += output.probabilities[step * labels + id];
        return logProbability(sum);
    }

    private static double logProbability(double value) {
        return Math.log(Math.max(1e-30, Math.min(1, value)));
    }

    private static double logAdd(double a, double b) {
        if (a == Double.NEGATIVE_INFINITY) return b;
        if (b == Double.NEGATIVE_INFINITY) return a;
        double maximum = Math.max(a, b);
        return maximum + Math.log1p(Math.exp(-Math.abs(a - b)));
    }

    public void close() {
        classificationReader.close();
        kanaReader.close();
        textReader.close();
        reader.close();
        detector.close();
    }
}
