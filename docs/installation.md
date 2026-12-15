# 導入手順

## 前提

- 所有するNP1へroot ADBで接続できること。root化の手順や純正ファームウェアは本リポジトリに含めません。
- 対象はAArch64 Linux、systemd 239の環境です。ファームウェア202404231204で確認しています。版は本体の `/etc/os-release` の `VERSION_ID` で確認します（`/etc/version` の値とは異なります）。
- 配備にはPython 3、ADB、完全な導入用パッケージが必要です。ソースから完全な配備物をビルドする場合は、さらにNode.js 24、Go 1.26以降、Clang/LLD、`pyelftools`、対応端末のリンク用ファイルを用意します。
- カメラ・録画・走行履歴には、読み取り可能なSDカードと関連する純正サービスが必要です。

## ビルドと配備

既存のNP1_modフォルダーを開きます。[新規導入用リリースのZIP](https://github.com/sochov/NP1_mod/releases) を使う場合は配布のSHA-256を照合し、`bin`、`tools`、`systemd`、`SHA256SUMS` が `artifacts/ncc/` の直下に来るように展開します。導入用ZIPは `np1cc-install-*-linux-arm64.zip` です。

ソースからビルドする場合は `powershell -NoProfile -ExecutionPolicy Bypass -File tools/build.ps1` を実行します。Goのパスは `-Go PATH_TO_GO`、依存インストール済みの場合は `-SkipInstall` で指定できます。Linux / macOSのビルドは `sh tools/build.sh` です。Linux / macOSでは、以下の `python` を `python3` に読み替えてください。配布元のパッケージのNode.jsやGoが要件より古い場合は、公式配布物を利用者のディレクトリへ展開して `PATH` の先頭に追加できます。

`adb devices -l` で対象を確認してから、`adb -s SERIAL shell id` で `uid=0(root)` を確認します。ADBサーバーを複数起動している場合は、NP1が見えるサーバーを調べ、同じシェルで `ADB_SERVER_SOCKET` を指定します。たとえばPowerShellで `$env:ADB_SERVER_SOCKET = 'tcp:127.0.0.1:5045'` を設定します。

`adb -s SERIAL shell systemctl is-active np1-owner-recovery.service` で方式を選びます。

| 方式 | 初回導入コマンド |
| --- | --- |
| `active` の既設所有者復旧サービスが `/etc` overlay を起動時に読み直す | `python tools/deploy.py --serial SERIAL --action install-owner-recovery` |
| 標準導入 | `python tools/deploy.py --serial SERIAL` |

所有者復旧方式では、同サービスの `Wants` に専用unitを登録し、専用の数値UID/GIDでWebを実行します。所有者の設定と既存の起動処理を保ち、Bluetoothの管理ブロックを追加します。取り消すときは `--action rollback-owner-recovery` を使います。標準導入の取り消しと再導入は [復旧手順](recovery.md) を参照してください。

`NCC_EXIT_STATUS=0` を確認し、`python tools/connect.py --serial SERIAL` でWebを転送します。新規導入の出力にある `Failed to stop np1-control-tailscale.service: Unit np1-control-tailscale.service not loaded.` は、まだ存在しないサービスを止めようとしたときの表示で、問題ありません。配備後、本体の `/tmp/ncc-stage`（約340MB、RAM上）は不要です。次の配備で再転送されるため、`adb -s SERIAL shell rm -rf /tmp/ncc-stage` で削除できます。

ビルドはフロントエンド、Goのテストと静的検査、Linux ARM64バイナリ、ナンバー認識のモデルと推論エンジン、Tailscale、ライセンス一覧、配備用manifestを生成します。Tailscaleは固定バージョンの公式AArch64配布物を取得し、公開SHA-256と照合してから成果物へ同梱します。成果物は `artifacts/ncc/` に置きます。配備はハッシュを確認し、変更前の復旧コピーを本体へ保存します。本体のNode.js常駐は不要ですが、導入・起動スクリプトは既存のPython 3を使用します。

## アクセス

| 経路 | URL |
| --- | --- |
| ADB転送 | `http://127.0.0.1/` / `https://127.0.0.1/` |
| 管理LAN | `http://本体の管理IP/` / `https://本体の管理IP/` |
| Tailscale登録後 | `http://本体のTailscale IP/` / `https://本体のTailscale IP/` |

本体は標準ポート80 / 443を使います。ホストの同じポートが使用中なら、`python tools/connect.py --serial SERIAL --http-port 8080 --port 8443` のようにホスト側の転送先を指定できます。Linuxの一般ユーザーは1024未満のポートを転送できないため、この指定が必要です。HTTPSは自己署名証明書のためブラウザーで警告される場合があります。`tools/connect.py` の指紋はADB経由で取得します。Webパスワードはなく、管理ネットワークへ接続できる端末が利用できます。

### このNP1のHTTPS証明書

1. 信頼できる管理ネットワークからNP1の管理画面を開きます。初回は所有者のtailnetで接続先を確認し、Tailscale IPのHTTPで開く方法があります。USB接続が利用できる場合はADB転送からも作成と指紋の確認ができます。
2. 「システム › 設定・バックアップ › このNP1のHTTPS証明書」で「このNP1のルート証明書を作成」を選びます。NP1本体で一度だけ行います。すでに作成済みなら、そのまま次に進みます。
3. 利用する各端末で「ルート証明書を取得」を選びます。取得した証明書のSHA-256指紋を、信頼できる経路で確認した画面の指紋と照合してからインストールします。iPhoneではプロファイルをインストールした後、「設定 › 一般 › 情報 › 証明書信頼設定」で該当するルート証明書の信頼を有効にします。[Appleの手順](https://support.apple.com/ja-jp/102390)も参照してください。
4. 「対象の接続先」に表示された管理IPやMagicDNS名をHTTPSで開きます。既存のHTTPS接続が残る場合はブラウザーを終了して開き直します。

スマホのIPや回線が変わっても再設定は不要です。管理IP、ホットスポットのIP、TailscaleのIPと本体で確認できたMagicDNS名・短縮名を同じサーバー証明書に含めます。接続先の変更を検知すると同じルートで自動更新します。アドレスの確認は約10秒ごと、機器名の確認は約1分ごとです。ADB転送の標準証明書と `tools/connect.py` が表示する指紋は変わりません。ルートの指紋は管理画面で確認します。

ルートの有効期間は5年です。ルートの再作成や利用停止は全端末に影響します。古いルートを各端末から削除し、再作成時は新しいルートをインストールしてください。

## 初期状態

常時テザリング用の専用APと、管理Webの起動処理を追加します。Wi-Fi / AP画面でSSID・認証・DHCPと実際の上流を確認してください。AP設定の変更時には無線接続が一時切断する場合があります。

初回導入でNP1CCの更新サービスを登録します。既定は **更新確認のみ・Wi-Fiのみ** で、管理画面の「システム › 設定・バックアップ › NP1 Control Center の更新」からすぐに確認できます。確認にはNP1のWi-FiからGitHubへ接続できることが必要です。 [NP1CCの自動更新](np1cc-auto-update.md)

純正ファームウェアの自動アップデートは、対応する純正ABIを保つため初回導入で無効になります。システム画面で再有効化でき、アンインストール時は導入前の設定に戻ります。

走行ロガーは有効な測位データを記録します。NAS自動バックアップ、AP・LEDの自動起動、NumberShareへの送信は所有者が各画面で設定します。Wi-Fi / 4Gの自動切替は回線設定を初めて保存すると始まります。

ナンバー認識の認識サービス（`np1-control-plate.service`）、学習済みモデル、推論エンジンも導入します。ナンバー画面で記録を有効にするまで認識は動作しません。読み上げを使う場合は、システム › LED / 音声でVOICEVOX APIのキーを設定してください。詳細は [ナンバー認識と発話](plate-recognition.md) を参照してください。

## Tailscale

通常のビルドと初回導入でTailscale本体とサービスも導入されます。認証情報はビルド成果物に含めず、自動ログインもしません。初回導入後、WebのTailscale画面から認証を開始し、表示されるリンクで所有者のtailnetへ登録します。既に登録済みの端末を更新する場合、保存済みstateと実行中サービスを通常のNP1CC更新で変更しません。

旧版のNP1CCを導入済みでTailscaleだけが未導入の場合は、通常ビルド後に `python tools/deploy.py --serial SERIAL --action install-vpn` を一度実行します。この移行も既存のTailscale stateがあれば保持します。DNSの上書き・他ノードのルート受入・Tailscale SSH・subnet広告は初期設定で無効です。既存のADB listenerがある対応環境では、専用firewall設定がTailscaleインターフェースからの接続を許可します。ADB listenerを新設する機能ではありません。

## 純正連携ヘルパー

通常の公開ソースだけでWeb / brokerをビルドできます。純正設定の変更や一部の純正サービス起動には、別途ビルドする専用ヘルパーが必要です。ヘルパーのソースは `tools/native/`、ビルド入口は `tools/build-native-*.py` と `tools/build-stock-start-helper.py` です。

完全な配備物のビルドには `resources/native-sysroot/` の `libc.so.6`、`libdl.so.2`、`libpthread.so.0`、`resources/libAplLib.so`、`resources/stock-service-inventory/DriveRec` が必要です。所有する対応端末から用意し、公開・再配布しないでください。

| 配置先 | 本体のファイル |
| --- | --- |
| `resources/native-sysroot/libc.so.6` / `libdl.so.2` / `libpthread.so.0` | `/lib/` の同名ファイル |
| `resources/libAplLib.so` | `/usr/local/lib/libAplLib.so` |
| `resources/stock-service-inventory/DriveRec` | `/usr/local/bin/DriveRec` |

たとえば `adb -s SERIAL pull /usr/local/bin/DriveRec resources/stock-service-inventory/` のように取得します。材料が揃った環境では全ネイティブヘルパーと録画連携を自動ビルドします。材料が欠けている場合は一覧を表示して停止します。その場合は導入用リリースZIPを使用できます。実機の純正ライブラリも実行時に照合し、未知のファームウェアには適用しません。

新規導入の完了判定には、Web、H.264録画フック、純正OTA抑止、更新確認API、Tailscale、認識サービス、回線設定の監視を含みます。録画設定が未保存の場合は純正相当の既定値を保存し、H.264ライブに必要な両カメラの出力を利用できるようにします。適用された設定の世代を照合します。配備後は前方・車内のH.264ライブ、録画一覧の最新MP4、更新画面の「更新を確認」を実機で確認してください。H.264ライブはWebRTCのUDPを使うため、ADB転送だけでは表示できません。本体のAP・管理LAN・Tailscaleのいずれかから開いて確認します。

録画フックと注入器のSHA-256、およびフック内のread-backシンボル位置は、固定の生成済みバイナリを前提にしません。通常ビルドは先にローカルのClangで両者を生成し、そのビルドで得た3値を`-ldflags`で同じNP1CCバイナリへ埋め込みます。ビルド後はNP1CCのAArch64 ELFに3値が含まれることを検証します。このため対応するClangの世代が異なって生成物のハッシュが変わっても、同一ビルド内の組合せだけを許可できます。

更新や取り消しは [復旧手順](recovery.md) を参照してください。
