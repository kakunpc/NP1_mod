# NP1_mod ナンバー認識モデルの出所

- `detector.tflite` はImageNet学習済みのMobileNetV2を初期値として追加学習した検出器です。上流の重みを含むモデル全体の再配布条件は確認未了です。 [検出器の出所と適用範囲](UPSTREAM_LICENSING.md)
- ocr.tflite / ocr-classification.tflite: NP1_mod readerを追加学習。MITコード・公開画像dyama/alpr_jpのMIT原文を保持。
- ppocrv6s_r5_rec.onnx / ppocrv6s_r5_w128.tflite / ppocrv6s_r5_w256.tflite / ppocrv6s_r4_w128.tflite: PaddlePaddle/PP-OCRv6_small_rec を改変・追加学習したもの。Apache-2.0。[上流モデルカードとライセンス](https://huggingface.co/PaddlePaddle/PP-OCRv6_small_rec)、Apache-2.0原文 notices/PP-OCRv5-Apache-2.0.txt。出力を273文字に限定し、実写切り出しと合成画像で学習。TFLite版は同じ重みを固定幅に変換したもの。r5はr4の特徴抽出器をそのまま使い、出力層を学習し直したもの（同じくApache-2.0）。ocr-kana.tflite はこの特徴抽出器にかな分類器を付けて追加学習したもの（同じくApache-2.0）。
- ppocrv5_r2-dictionary.json: 従来のPP-OCRv5由来の辞書。PaddlePaddle/PP-OCRv5_mobile_rec_onnx（Hugging Face、Apache-2.0、原文 notices/PP-OCRv5-Apache-2.0.txt）に基づく。
- ppocrv6_rec.onnx / ppocr-dictionary.json: bukuroo/Lipla-jp、固定revision 947afab7678ff50d7101e5cf802de25e9d4d0fe1。モデルカードはMIT表記、原文PPOCR_MODEL_CARD.mdとLIPLA_MIT_LICENSE.txtを保持。
- ONNX Runtime 1.30.0 AArch64: Microsoft、MIT。NP1用の推論ランタイムです。 [ライセンス原文](ONNX_RUNTIME_LICENSE.txt)
- 動画追加学習: star ceders「青山六本木4K」 https://www.youtube.com/watch?v=xyBgpYw2uQs 、取得時Creative Commons Attribution (reuse allowed)表記を確認。2フレームを切り出して地名・かなの一部に確認ラベルを付与。
- 評価動画: star ceders「皇居一周4K」 https://www.youtube.com/watch?v=WDuJABJWcXU 、同じくCC BY表記を保存。評価用の車両例は学習から除外。

元動画・教師ラベル候補・拡張特徴キャッシュは公開配布の対象外です。旧版の資料にあるLipla-jpの記述は、その版で教師として使用したモデルを指します。現行版は上記固定リビジョンを出所とするOCRモデルも使用します。
