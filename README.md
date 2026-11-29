# tepra-print

キングジム製ラベルライター **TEPRA PRO SR520**（および同系プロトコル採用機種）を Linux / WSL2 環境から直接 USB 制御してラベル印刷を行う Go 言語製 CLI ユーティリティです。

テキスト印刷だけでなく、パイプ（標準入力）やコマンドライン引数からの **QRコード・各種バーコード生成および連続印刷** に対応しています。

## 主な機能

- **USB 直接制御 (`libusb` / `gousb`)**: 公式ドライバ不要で Linux から直接ラスタデータを転送
- **装着テープ幅の自動検出**: 本体ステータスから装着中のカートリッジ幅（$4\text{ mm} \sim 24\text{ mm}$ 等）を自動取得
- **テキスト・複数行印字**: パイプ入力・引数からの文字列描画、拡大倍率や上下位置オフセットの微調整に対応
- **1次元 / 2次元バーコード生成**:
  - 2次元コード: `qr` (誤り訂正レベル L/M/Q/H 対応), `datamatrix`
  - 1次元バーコード: `code128`, `code39`, `jan` (`ean13` / `ean8`), `itf`, `nw7` (`codabar`)
- **安定した連続印刷と安全な中断処理**:
  - 印刷およびオートカッター動作の完了を待機してからジョブを終了
  - `Ctrl-C` (`SIGINT` / `SIGTERM`) 中断時にもジョブ終端コマンドを自動送出し、次回印刷時のバッファ混入を防止

## 動作確認機種

- KING JIM TEPRA PRO **SR520** (`0d8a:0103`, $180\text{ dpi}$ / $128\text{ dots}$)
- `-dpi 360` オプション指定により SR920 等の $360\text{ dpi}$ 機種にも対応可能

## 必要要件

- Linux または WSL2
- Go 1.21 以上
- `libusb-1.0` 開発パッケージ

Debian / Ubuntu 系ディストリビューションの場合:

```bash
sudo apt update
sudo apt install -y libusb-1.0-0-dev pkg-config
```

## ビルドとセットアップ

```bash
# 依存パッケージの取得とビルド (build/tepra-print が生成されます)
make

# /usr/local/bin へインストールする場合
sudo make install
```

### udev ルールの設定（実機 Linux 環境）

一般ユーザー権限で USB デバイス（`0d8a:0103`）へアクセスできるように udev ルールを登録します。

```bash
sudo make udev
```

### WSL2 環境から利用する場合

Windows 側の管理者 PowerShell から `usbipd-win` を使用して SR520 を WSL2 にアタッチしてください。

```powershell
usbipd list
usbipd bind --busid <BUSID>
usbipd attach --wsl --busid <BUSID>
```

## 使い方

### プリンタ情報の確認・テープ操作

```bash
# デバイスIDと装着中のテープ幅を表示
./build/tepra-print -info

# テープ送り（フィード）のみ実行
./build/tepra-print -feed

# テープカットのみ実行
./build/tepra-print -cut

# 本体バッファのクリアとUSBリセット（異常終了時の復旧用）
./build/tepra-print -reset
```

### テキスト印刷

```bash
# オプション指定でテキスト印刷
./build/tepra-print -text "SERVER-01"

# 位置引数から印刷
./build/tepra-print "192.168.1.10"

# 標準入力（パイプ）から複数行テキストを印刷（文字倍率2倍）
printf "RACK-A01\n192.168.1.10" | ./build/tepra-print -scale 2
```

### バーコード・QRコード印刷

```bash
# Code128 バーコードを印刷
./build/tepra-print -text "AST-0000001" -barcode code128

# パイプ入力から QR コードを印刷
echo "https://example.com" | ./build/tepra-print -barcode qr

# QR コードの右横にキャプション文字列を添えて印刷
echo "https://example.com" | ./build/tepra-print -type qr -caption "WEB" -scale 2

# JAN-13 (EAN-13) バーコードを印刷
./build/tepra-print -barcode jan -text "4901234567894"

# ハーフカット有効で2枚連続印刷
./build/tepra-print -text "AST-0000001" -barcode code128 -cutmode half-cut -copies 2
```

## コマンドラインオプション一覧

| オプション | デフォルト | 説明 |
| :--- | :--- | :--- |
| `-text` | `""` | 印字する文字列（未指定時は位置引数または標準入力から取得） |
| `-barcode`, `-type` | `""` | バーコード種別 (`qr`, `datamatrix`, `code128`, `code39`, `jan`, `ean`, `itf`, `nw7`) |
| `-qr-level` | `"M"` | QRコード誤り訂正レベル (`L`, `M`, `Q`, `H`) |
| `-bar-scale` | `0` | バーコードの1セル拡大ドット数（`0` でテープ幅・DPI に応じて自動計算） |
| `-caption` | `""` | バーコードに添える任意のラベル文字列 |
| `-show-text` | `false` | 2次元コード（QR / DataMatrix）の右横に元テキストを印字 |
| `-no-text` | `false` | バーコード下の添字テキストを非表示にする |
| `-scale` | `3` | テキスト印字時の文字拡大倍率 |
| `-tapewidth` | `0` | テープ幅 mm（`0` で本体から自動検出、取得不可時は `12`） |
| `-length` | `0` | ラベル長 mm（`0` で自動算出、`-1` でプリンタ自動長制御） |
| `-margin` | `0` | 印刷開始オフセット mm |
| `-end-margin` | `2.0` | 印字終端からカット位置までの余白 mm |
| `-yoffset` | `0` | 縦方向の印字位置微調整ドット数（正で下、負で上へ移動） |
| `-contrast` | `0` | 印刷濃度（`-3` 〜 `3`） |
| `-cutmode` | `"cut"` | カット動作（`cut`, `half-cut`, `job-cut`, `job-half-cut`, `none`） |
| `-copies` | `1` | 印刷枚数 |
| `-dpi` | `180` | プリンタ解像度（SR520: `180` / SR920等: `360`） |
| `-height-dots` | `0` | 縦ドット数の手動指定（`0` でテープ幅と DPI から自動計算） |
| `-info` | `false` | プリンタ情報と装着テープ幅を表示して終了 |
| `-feed` | `false` | テープ送りのみ実行して終了 |
| `-cut` | `false` | テープカットのみ実行して終了 |
| `-reset` | `false` | 未完了ジョブの破棄と USB リセットを実行して終了 |
| `-no-wait` | `false` | 印刷・カット動作の物理完了待機をスキップ |
| `-debug` | `false` | USB 送受信パケットの HEX ダンプを表示 |

## 謝辞

通信プロトコルおよび制御コマンド体系の実装にあたり、[nyacom/tepraprint](https://github.com/nyacom/tepraprint) の解析・実装を参考にさせていただきました。

## ライセンス

MIT License