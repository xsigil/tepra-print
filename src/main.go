package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"flag"
	"fmt"
	"image"
	"image/color"
	"io"
	"log"
	"math"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/boombuler/barcode"
	"github.com/boombuler/barcode/codabar"
	"github.com/boombuler/barcode/code128"
	"github.com/boombuler/barcode/code39"
	"github.com/boombuler/barcode/datamatrix"
	"github.com/boombuler/barcode/ean"
	"github.com/boombuler/barcode/qr"
	"github.com/boombuler/barcode/twooffive"
	"github.com/google/gousb"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
)

const (
	// King Jim TEPRA PRO USB IDs (SR520 / SR920 等共通)
	vendorID  = gousb.ID(0x0d8a)
	productID = gousb.ID(0x0103)

	// pytepraの USB_TIMEOUT = 60000 (60秒) に準拠
	// 印刷・カット動作中はプリンタ側がUSB OUT転送をブロック(NAK)し続けるため長めに設定する
	usbWriteTimeout = 60 * time.Second
)

// テープカットモード定義 (pytepraのTape_cut_modeに準拠)
var (
	cutModeNone       = []byte{0x1b, 0x7b, 0x07, 0x43, 0x00, 0x00, 0x00, 0x00, 0x43, 0x7d}
	cutModeCut        = []byte{0x1b, 0x7b, 0x07, 0x43, 0x03, 0x01, 0x01, 0x01, 0x49, 0x7d}
	cutModeHalfCut    = []byte{0x1b, 0x7b, 0x07, 0x43, 0x02, 0x02, 0x01, 0x01, 0x49, 0x7d}
	cutModeJobCut     = []byte{0x1b, 0x7b, 0x07, 0x43, 0x03, 0x00, 0x01, 0x01, 0x48, 0x7d}
	cutModeJobHalfCut = []byte{0x1b, 0x7b, 0x07, 0x43, 0x02, 0x00, 0x01, 0x01, 0x47, 0x7d}

	// ジョブ終了コマンド (pytepraの cmd_job_terminate)
	cmdJobTerminate = []byte{0x1b, 0x7b, 0x03, 0x40, 0x40, 0x7d}
)

// validateCmd はコマンドの4バイト目以降の合計値(下位1バイト)をチェックサムとして付与し、0x7dで閉じます。
func validateCmd(cmd []byte) ([]byte, error) {
	if len(cmd) < 4 {
		return nil, fmt.Errorf("コマンド長が不足しています (len=%d)", len(cmd))
	}
	var sum byte
	for _, b := range cmd[3:] {
		sum += b
	}
	res := make([]byte, 0, len(cmd)+2)
	res = append(res, cmd...)
	res = append(res, sum, 0x7d)
	return res, nil
}

// sendDataCtx は指定コンテキストとタイムアウトでUSB OUTエンドポイントへパケットを書き込みます。
func sendDataCtx(parentCtx context.Context, ep *gousb.OutEndpoint, data []byte, timeout time.Duration, debug bool) error {
	if debug {
		fmt.Printf("DEBUG TX (%3d bytes): %x\n", len(data), data)
	}
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	_, err := ep.WriteContext(ctx, data)
	if err != nil {
		return fmt.Errorf("USB書き込みエラー: %w", err)
	}
	return nil
}

// drainInEndpoint はUSB INエンドポイントに滞留しているプリンタステータス応答を一度だけ排出します。
func drainInEndpoint(inEp *gousb.InEndpoint, stepTimeout time.Duration, debug bool, tag string) int {
	if inEp == nil {
		return 0
	}
	total := 0
	buf := make([]byte, 64)
	for {
		rctx, cancel := context.WithTimeout(context.Background(), stepTimeout)
		n, err := inEp.ReadContext(rctx, buf)
		timedOut := rctx.Err() != nil
		cancel()

		if n > 0 {
			total += n
			if debug {
				fmt.Printf("DEBUG RX [%s] (%2d bytes): %x\n", tag, n, buf[:n])
			}
		}
		if err != nil {
			if !timedOut && debug {
				fmt.Printf("DEBUG RX [%s] err: %v\n", tag, err)
			}
			break
		}
		if n == 0 {
			break
		}
	}
	return total
}

// inEndpointListener はタイムアウトによるキャンセル連発(USBIP unlink競合)を起こさずに、
// ジョブ終了まで単一のブロッキングReadでプリンタからの完了・ステータス通知を受信します。
type inEndpointListener struct {
	inEp       *gousb.InEndpoint
	debug      bool
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	mu         sync.Mutex
	lastRxTime time.Time
	packets    int
}

func startInListener(inEp *gousb.InEndpoint, debug bool) *inEndpointListener {
	ctx, cancel := context.WithCancel(context.Background())
	l := &inEndpointListener{
		inEp:   inEp,
		debug:  debug,
		cancel: cancel,
	}
	if inEp == nil {
		return l
	}

	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		buf := make([]byte, 64)
		for {
			if ctx.Err() != nil {
				return
			}
			n, err := inEp.ReadContext(ctx, buf)
			if n > 0 {
				l.mu.Lock()
				l.lastRxTime = time.Now()
				l.packets++
				l.mu.Unlock()
				if l.debug {
					fmt.Printf("DEBUG RX [async] (%2d bytes): %x\n", n, buf[:n])
				}
			}
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
	}()
	return l
}

func (l *inEndpointListener) stats() (time.Time, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastRxTime, l.packets
}

func (l *inEndpointListener) stop() {
	l.cancel()
	l.wg.Wait()
}

// waitJobFinished は GET_PORT_STATUS (0xc1, 0x01) の状態変化および推定印字・カット時間から、
// 物理的なテープ送りとオートカッター動作が完全に終わるまで待機します。
func waitJobFinished(sigCtx context.Context, dev *gousb.Device, listener *inEndpointListener, preStatus []byte, estWait time.Duration, debug bool) {
	start := time.Now()
	deadline := start.Add(60 * time.Second)
	sawStatusDiff := false
	idleStreak := 0

	// モーター始動まで少し待つ
	select {
	case <-sigCtx.Done():
		return
	case <-time.After(300 * time.Millisecond):
	}

	for time.Now().Before(deadline) {
		if sigCtx.Err() != nil {
			return
		}

		elapsed := time.Since(start)
		lastRx, _ := listener.stats()
		rxQuiet := lastRx.IsZero() || time.Since(lastRx) >= 500*time.Millisecond

		_, curStatus, err := getTapeWidthMm(dev)
		if err == nil && len(preStatus) > 0 && len(curStatus) == len(preStatus) {
			if !bytes.Equal(curStatus, preStatus) {
				if !sawStatusDiff && debug {
					fmt.Printf("DEBUG status busy: %x (idle=%x)\n", curStatus, preStatus)
				}
				sawStatusDiff = true
				idleStreak = 0
			} else if sawStatusDiff {
				idleStreak++
				if debug {
					fmt.Printf("DEBUG status returned idle (%d/3): %x\n", idleStreak, curStatus)
				}
				// ビジー状態からアイドル状態に戻り、連続3回(約750ms)安定していればカット完了
				if idleStreak >= 3 && elapsed >= 1500*time.Millisecond && rxQuiet {
					return
				}
			}
		}

		// ステータスバイトに変化が出ない機種・モードでは推定印字+カット時間経過かつ受信静止で完了とする
		if !sawStatusDiff && elapsed >= estWait && rxQuiet {
			return
		}

		select {
		case <-sigCtx.Done():
			return
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// getDeviceID はUSBコントロール転送(GET_DEVICE_ID)でプリンタ識別文字列を取得します。
func getDeviceID(dev *gousb.Device) (string, error) {
	buf := make([]byte, 0x400)
	n, err := dev.Control(0xa1, 0x00, 0x00, 0x00, buf)
	if err != nil {
		return "", fmt.Errorf("GET_DEVICE_ID失敗: %w", err)
	}
	if n <= 2 {
		return "", nil
	}
	clean := bytes.TrimRight(buf[2:n], "\x00")
	return string(clean), nil
}

// getTapeWidthMm はUSBコントロール転送(GET_PORT_STATUS)から装着中のテープ幅(mm)と生ステータス8バイトを取得します。
func getTapeWidthMm(dev *gousb.Device) (int, []byte, error) {
	status := make([]byte, 0x08)
	n, err := dev.Control(0xc1, 0x01, 0x00, 0x00, status)
	if err != nil {
		return 0, nil, fmt.Errorf("GET_PORT_STATUS失敗: %w", err)
	}
	if n < 4 {
		return 0, status[:n], fmt.Errorf("ステータス応答が短すぎます (%d bytes)", n)
	}

	tapeWidthMap := map[byte]int{
		0x00: 0,   // 未装着
		0x01: 6,   // 6mm
		0x02: 9,   // 9mm
		0x03: 12,  // 12mm
		0x04: 18,  // 18mm
		0x05: 24,  // 24mm
		0x06: 36,  // 36mm
		0x07: 48,  // 48mm
		0x0b: 4,   // 4mm
		0x21: 50,  // 50mm
		0x23: 100, // 100mm
	}

	out := make([]byte, n)
	copy(out, status[:n])

	if w, ok := tapeWidthMap[out[3]]; ok {
		return w, out, nil
	}
	return 0, out, nil
}

// printableDotsForTape はプリンタ解像度(dpi)とテープ幅(mm)から有効印字ドット高さを返します。
func printableDotsForTape(tapeWidthMm int, dpi int) int {
	if dpi <= 180 {
		// SR520等の180dpi・128dotヘッド機における各テープ幅の印字ドット数
		switch tapeWidthMm {
		case 4:
			return 24
		case 6:
			return 32
		case 9:
			return 48
		case 12:
			return 64 // 約9.0mm
		case 18:
			return 96 // 約13.5mm
		case 24:
			return 128 // 約18.1mm (ヘッド最大幅)
		default:
			dots := ((tapeWidthMm * 6) / 8) * 8
			if dots < 16 {
				return 16
			}
			if dots > 128 {
				return 128
			}
			return dots
		}
	}

	// SR920等の360dpi・384dotヘッド機
	dots := ((tapeWidthMm * 12) / 8) * 8
	if dots < 16 {
		return 16
	}
	return dots
}

// resolveInputText は -text オプション、位置引数、パイプ(標準入力)の優先順で印字文字列を取得します。
func resolveInputText(textVal string, textExplicit bool, args []string, isBarcode bool) (string, error) {
	if textExplicit {
		return textVal, nil
	}
	if len(args) > 0 {
		return strings.Join(args, " "), nil
	}

	stat, err := os.Stdin.Stat()
	if err == nil && (stat.Mode()&os.ModeCharDevice) == 0 {
		raw, readErr := io.ReadAll(os.Stdin)
		if readErr != nil {
			return "", fmt.Errorf("標準入力の読み取りエラー: %w", readErr)
		}
		trimmed := strings.TrimRight(string(raw), "\r\n")
		if trimmed != "" {
			return trimmed, nil
		}
	}

	if isBarcode {
		return "", fmt.Errorf("バーコード化する文字列が指定されていません。パイプ標準入力、-text オプション、または引数で指定してください")
	}
	return "TEST PRINT", nil
}

// renderTextImage は指定された文字列（複数行対応）を描画したグレースケール画像を生成します。
func renderTextImage(text string, heightPx int, scale int, yOffsetPx int) *image.Gray {
	if scale < 1 {
		scale = 1
	}

	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	lineStep := 15
	maxLineW := 0
	for _, line := range lines {
		w := font.MeasureString(basicfont.Face7x13, line).Ceil()
		if w > maxLineW {
			maxLineW = w
		}
	}
	if maxLineW < 1 {
		maxLineW = 7
	}

	baseW := maxLineW + 12
	baseH := len(lines)*lineStep + 4

	tmpImg := image.NewGray(image.Rect(0, 0, baseW, baseH))
	for y := 0; y < baseH; y++ {
		for x := 0; x < baseW; x++ {
			tmpImg.SetGray(x, y, color.Gray{Y: 255})
		}
	}

	for idx, line := range lines {
		baselineY := 14 + idx*lineStep
		d := &font.Drawer{
			Dst:  tmpImg,
			Src:  image.Black,
			Face: basicfont.Face7x13,
			Dot:  fixed.Point26_6{X: fixed.I(6), Y: fixed.I(baselineY)},
		}
		d.DrawString(line)
	}

	dstW := baseW * scale
	dstH := heightPx
	dstImg := image.NewGray(image.Rect(0, 0, dstW, dstH))
	for y := 0; y < dstH; y++ {
		for x := 0; x < dstW; x++ {
			dstImg.SetGray(x, y, color.Gray{Y: 255})
		}
	}

	scaledH := baseH * scale
	offsetY := (dstH-scaledH)/2 + yOffsetPx

	for y := 0; y < baseH; y++ {
		for x := 0; x < baseW; x++ {
			if tmpImg.GrayAt(x, y).Y < 128 {
				for sy := 0; sy < scale; sy++ {
					for sx := 0; sx < scale; sx++ {
						py := offsetY + y*scale + sy
						px := x*scale + sx
						if py >= 0 && py < dstH && px >= 0 && px < dstW {
							dstImg.SetGray(px, py, color.Gray{Y: 0})
						}
					}
				}
			}
		}
	}

	return dstImg
}

// barcodeOptions はバーコード生成・描画に関する設定を保持します。
type barcodeOptions struct {
	barcodeType string
	qrLevel     string
	barScale    int
	dpi         int
	textScale   int
	yOffsetPx   int
	caption     string
	showText    bool
	noText      bool
}

func isBlackModule(bc barcode.Barcode, x, y int) bool {
	g := color.GrayModel.Convert(bc.At(x, y)).(color.Gray)
	return g.Y < 128
}

func parseQRLevel(lvl string) (qr.ErrorCorrectionLevel, error) {
	switch strings.ToUpper(strings.TrimSpace(lvl)) {
	case "L":
		return qr.L, nil
	case "M", "":
		return qr.M, nil
	case "Q":
		return qr.Q, nil
	case "H":
		return qr.H, nil
	default:
		return qr.M, fmt.Errorf("不正なQR誤り訂正レベル %q です (L, M, Q, H のいずれかを指定してください)", lvl)
	}
}

// renderBarcodeImage は1次元バーコードまたは2次元コード(QR/DataMatrix)を生成し、整数倍スケーリングして描画します。
func renderBarcodeImage(content string, heightPx int, opt barcodeOptions) (*image.Gray, error) {
	kind := strings.ToLower(strings.TrimSpace(opt.barcodeType))

	var bc barcode.Barcode
	var err error
	is2D := false
	default1DCaption := content

	switch kind {
	case "qr", "qrcode":
		is2D = true
		lvl, lvlErr := parseQRLevel(opt.qrLevel)
		if lvlErr != nil {
			return nil, lvlErr
		}
		bc, err = qr.Encode(content, lvl, qr.Auto)

	case "datamatrix", "dm":
		is2D = true
		bc, err = datamatrix.Encode(content)

	case "code128", "c128":
		bc, err = code128.Encode(content)

	case "code39", "c39":
		isStd := true
		for _, r := range content {
			if !strings.ContainsRune("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ-. $/+%", r) {
				isStd = false
				break
			}
		}
		bc, err = code39.Encode(content, false, !isStd)

	case "jan", "jan13", "jan8", "ean", "ean13", "ean8":
		bc, err = ean.Encode(strings.TrimSpace(content))
		if err == nil && bc != nil {
			default1DCaption = bc.Content()
		}

	case "itf", "2of5":
		bc, err = twooffive.Encode(strings.TrimSpace(content), true)

	case "nw7", "codabar":
		upper := strings.ToUpper(strings.TrimSpace(content))
		if len(upper) > 0 {
			first := upper[0]
			last := upper[len(upper)-1]
			hasStart := first >= 'A' && first <= 'D'
			hasEnd := len(upper) > 1 && last >= 'A' && last <= 'D'
			if !hasStart && !hasEnd {
				upper = "A" + upper + "A"
			}
		}
		bc, err = codabar.Encode(upper)

	default:
		return nil, fmt.Errorf("未対応のバーコード種別 %q です (対応: qr, code128, code39, jan, ean, itf, nw7, datamatrix)", opt.barcodeType)
	}

	if err != nil {
		return nil, fmt.Errorf("バーコード(%s)のエンコードに失敗しました: %w", kind, err)
	}

	bounds := bc.Bounds()
	srcW := bounds.Dx()
	srcH := bounds.Dy()

	if is2D {
		modScale := opt.barScale
		if modScale <= 0 {
			availH := heightPx - 4
			if availH < srcH {
				availH = heightPx
			}
			if availH < srcH {
				return nil, fmt.Errorf("2次元コードの縦ドット数(%d px)がテープの印字可能幅(%d px)を超えています。文字数を減らすか太いテープを使用してください", srcH, heightPx)
			}
			modScale = availH / srcH
		} else if srcH*modScale > heightPx {
			return nil, fmt.Errorf("指定された拡大率(-bar-scale=%d)ではコード高さ(%d px)が印字可能幅(%d px)を超えます", modScale, srcH*modScale, heightPx)
		}

		codeW := srcW * modScale
		codeH := srcH * modScale
		quietX := 4 * modScale

		sideText := opt.caption
		if sideText == "" && opt.showText && !opt.noText {
			sideText = content
		}

		var textImg *image.Gray
		totalW := codeW + quietX*2
		if sideText != "" {
			textImg = renderTextImage(sideText, heightPx, opt.textScale, opt.yOffsetPx)
			totalW = quietX + codeW + (quietX / 2) + textImg.Bounds().Dx() + (quietX / 2)
		}

		dstImg := image.NewGray(image.Rect(0, 0, totalW, heightPx))
		for y := 0; y < heightPx; y++ {
			for x := 0; x < totalW; x++ {
				dstImg.SetGray(x, y, color.Gray{Y: 255})
			}
		}

		startY := (heightPx-codeH)/2 + opt.yOffsetPx
		for y := 0; y < srcH; y++ {
			for x := 0; x < srcW; x++ {
				if isBlackModule(bc, bounds.Min.X+x, bounds.Min.Y+y) {
					for dy := 0; dy < modScale; dy++ {
						for dx := 0; dx < modScale; dx++ {
							px := quietX + x*modScale + dx
							py := startY + y*modScale + dy
							if px >= 0 && px < totalW && py >= 0 && py < heightPx {
								dstImg.SetGray(px, py, color.Gray{Y: 0})
							}
						}
					}
				}
			}
		}

		if textImg != nil {
			textStartX := quietX + codeW + (quietX / 2)
			tb := textImg.Bounds()
			for y := 0; y < tb.Dy() && y < heightPx; y++ {
				for x := 0; x < tb.Dx(); x++ {
					if textImg.GrayAt(x, y).Y < 128 {
						px := textStartX + x
						if px >= 0 && px < totalW {
							dstImg.SetGray(px, pyOrY(y), color.Gray{Y: 0})
						}
					}
				}
			}
		}

		return dstImg, nil
	}

	modW := opt.barScale
	if modW <= 0 {
		if opt.dpi >= 300 {
			modW = 3
		} else {
			modW = 2
		}
	}

	quietX := 8 * modW
	barAreaW := srcW * modW

	labelStr := opt.caption
	if labelStr == "" {
		labelStr = strings.ReplaceAll(strings.ReplaceAll(default1DCaption, "\r\n", " "), "\n", " ")
	}
	drawLabel := !opt.noText && heightPx >= 32 && labelStr != ""

	totalW := barAreaW + quietX*2
	labelW := 0
	if drawLabel {
		labelW = font.MeasureString(basicfont.Face7x13, labelStr).Ceil()
		if labelW+12 > totalW {
			totalW = labelW + 12
		}
	}

	dstImg := image.NewGray(image.Rect(0, 0, totalW, heightPx))
	for y := 0; y < heightPx; y++ {
		for x := 0; x < totalW; x++ {
			dstImg.SetGray(x, y, color.Gray{Y: 255})
		}
	}

	barTop := 2 + opt.yOffsetPx
	barBottom := heightPx - 2 + opt.yOffsetPx
	if drawLabel {
		barBottom = heightPx - 16 + opt.yOffsetPx
		if barBottom <= barTop+8 {
			drawLabel = false
			barBottom = heightPx - 2 + opt.yOffsetPx
		}
	}

	barStartX := (totalW - barAreaW) / 2
	sampleY := bounds.Min.Y

	for x := 0; x < srcW; x++ {
		if isBlackModule(bc, bounds.Min.X+x, sampleY) {
			for dx := 0; dx < modW; dx++ {
				px := barStartX + x*modW + dx
				if px >= 0 && px < totalW {
					for py := barTop; py < barBottom; py++ {
						if py >= 0 && py < heightPx {
							dstImg.SetGray(px, py, color.Gray{Y: 0})
						}
					}
				}
			}
		}
	}

	if drawLabel {
		textX := (totalW - labelW) / 2
		d := &font.Drawer{
			Dst:  dstImg,
			Src:  image.Black,
			Face: basicfont.Face7x13,
			Dot:  fixed.Point26_6{X: fixed.I(textX), Y: fixed.I(barBottom + 13)},
		}
		d.DrawString(labelStr)
	}

	return dstImg, nil
}

func pyOrY(y int) int {
	return y
}

// imageToRasterBytes は画像をpytepraのimage2byte相当(270度回転+1bitパッキング)のバイト列に変換します。
func imageToRasterBytes(img *image.Gray, tapeHeightPixels int) []byte {
	bounds := img.Bounds()
	imgW := bounds.Dx()
	dataBytes := tapeHeightPixels / 8

	raster := make([]byte, 0, imgW*dataBytes)

	for x := 0; x < imgW; x++ {
		for b := 0; b < dataBytes; b++ {
			var byteVal byte
			for bit := 0; bit < 8; bit++ {
				srcY := (tapeHeightPixels - 1) - (b*8 + bit)
				if srcY >= 0 && srcY < bounds.Dy() {
					if img.GrayAt(x, srcY).Y < 128 {
						byteVal |= (1 << (7 - bit))
					}
				}
			}
			raster = append(raster, byteVal)
		}
	}

	return raster
}

// printBarcodeExamples は対応しているバーコード規格の仕様とコマンド例を出力します。
func printBarcodeExamples(w io.Writer) {
	const examplesText = `対応バーコード規格一覧 (-barcode / -type オプション)
================================================================================

【2次元コード】
  qr (エイリアス: qrcode)
    規格  : QRコード (ISO/IEC 18004 モデル2 / バージョン自動選択)
    文字種: 数字、英数字、バイナリ (UTF-8 日本語を含む任意の文字列)
    補足  : -qr-level で誤り訂正レベルを指定可能 (L:約7%, M:約15%[既定], Q:約25%, H:約30%)
    実行例: echo "https://example.com" | tepra-print -barcode qr
            tepra-print -barcode qr -qr-level H -caption "管理票" -text "AST-0000001"

  datamatrix (エイリアス: dm)
    規格  : DataMatrix (ECC 200 / ISO/IEC 16022)
    文字種: ASCII文字列・バイナリデータ (小型部品や省スペース管理向け)
    実行例: tepra-print -barcode datamatrix -text "SN-2026-0001"

【1次元バーコード】
  code128 (エイリアス: c128)
    規格  : CODE 128 (ISO/IEC 15417)
    文字種: ASCII全128文字 (数字・英大文字・英小文字・記号)
    補足  : 高密度で文字種の制限が少なく、資産管理・シリアル番号ラベルに最適
    実行例: tepra-print -barcode code128 -text "AST-0000001"

  code39 (エイリアス: c39)
    規格  : CODE 39 (ISO/IEC 16388)
    文字種: 数字(0-9)、英大文字(A-Z)、記号(- . $ / + % およびスペース)
    補足  : 範囲外のASCII文字が含まれる場合は自動で拡張モード(Full ASCII)へ切替
    実行例: tepra-print -barcode code39 -text "RACK-01A"

  jan / ean (エイリアス: jan13, jan8, ean13, ean8)
    規格  : JANコード / EANコード (JIS X 0507 / ISO/IEC 15420)
    文字種: 数字のみ (固定長)
            ・JAN-13 (標準): 12桁 (チェックディジット自動計算) または 13桁
            ・JAN-8  (短縮): 7桁  (チェックディジット自動計算) または 8桁
    実行例: tepra-print -barcode jan -text "490123456789"
            tepra-print -barcode jan8 -text "4901234"

  itf (エイリアス: 2of5)
    規格  : Interleaved 2 of 5 (ITF)
    文字種: 数字のみ (偶数桁が必須)
    補足  : 物流用の集合包装コード(ITF-14等)で使用される高密度数値コード
    実行例: tepra-print -barcode itf -text "14901234567891"

  nw7 (エイリアス: codabar)
    規格  : NW-7 (Codabar)
    文字種: 数字(0-9)、記号(- $ : / . +)、スタート/ストップ文字(A〜D)
    補足  : 先頭・末尾に A〜D がない場合は自動で 'A' を前後に補完して生成
    実行例: tepra-print -barcode nw7 -text "A1234567A"

【バーコード関連の共通オプション】
  -bar-scale <N> : 最小バー幅 / 1セルのドット倍率を指定 (0 でテープ幅・DPIに応じて自動調整)
  -caption <STR> : バーコード下(1次元)または右横(2次元)の添字を任意の文字列に変更
  -show-text     : 2次元コード(qr / datamatrix)の右横に元テキストを印字
  -no-text       : バーコードの添字テキストを非表示にする
`
	fmt.Fprint(w, examplesText)
}

func main() {
	infoFlag := flag.Bool("info", false, "プリンタ情報と装着テープ幅を表示して終了")
	feedFlag := flag.Bool("feed", false, "テープ送り(フィード)のみ実行して終了")
	cutFlag := flag.Bool("cut", false, "テープカットのみ実行して終了")
	resetFlag := flag.Bool("reset", false, "未完了ジョブの破棄(0x0c + 0x40)とUSBリセットを実行して初期化")
	barcodeExamplesFlag := flag.Bool("barcode-examples", false, "対応バーコードの規格一覧と使用例を標準出力に表示して終了")
	textFlag := flag.String("text", "", "印字する文字列 (未指定時は引数またはパイプ標準入力から取得)")

	var barcodeType string
	flag.StringVar(&barcodeType, "barcode", "", "バーコード種別 (qr, code128, code39, jan, ean, itf, nw7, datamatrix)")
	flag.StringVar(&barcodeType, "type", "", "バーコード種別 (-barcode のエイリアス)")

	qrLevelFlag := flag.String("qr-level", "M", "QRコード誤り訂正レベル (L, M, Q, H)")
	barScaleFlag := flag.Int("bar-scale", 0, "バーコードの1セル拡大ドット数 (0でテープ幅・DPIに合わせて自動調整)")
	captionFlag := flag.String("caption", "", "バーコードに添える任意のラベル文字列")
	showTextFlag := flag.Bool("show-text", false, "2次元コード(QR/DataMatrix)の右横に元テキストを印字する")
	noTextFlag := flag.Bool("no-text", false, "バーコードの添字テキストを非表示にする")

	tapeWidthFlag := flag.Int("tapewidth", 0, "テープ幅(mm)を指定 (0の場合は本体から自動取得、失敗時は12mm)")
	lengthMmFlag := flag.Int("length", 0, "印刷ラベル長(mm)を指定 (0で印字幅から自動算出、-1でプリンタ自動長 0x0000)")
	// tepraprintの --print-margin デフォルト(0mm)に準拠
	marginFlag := flag.Int("margin", 0, "印刷開始オフセット(mm) (tepraprint準拠のデフォルト: 0)")
	endMarginFlag := flag.Float64("end-margin", 2.0, "印字終端からカット位置までの余白(mm)")
	contrastFlag := flag.Int("contrast", 0, "印刷濃度 (-3 〜 3)")
	dpiFlag := flag.Int("dpi", 180, "プリンタ解像度 (SR520: 180 / SR920等: 360)")
	heightDotsFlag := flag.Int("height-dots", 0, "縦ドット数を手動指定 (0の場合はテープ幅とDPIから自動計算)")
	yOffsetFlag := flag.Int("yoffset", 0, "縦方向の印字位置微調整ドット数 (正で下へ、負で上へ移動)")
	cutModeFlag := flag.String("cutmode", "cut", "カットモード (none, cut, half-cut, job-cut, job-half-cut)")
	copiesFlag := flag.Int("copies", 1, "印刷枚数")
	scaleFlag := flag.Int("scale", 3, "テキスト印字時の文字拡大倍率")
	noWaitFlag := flag.Bool("no-wait", false, "印刷・カット動作の物理完了待機をスキップする")
	debugFlag := flag.Bool("debug", false, "送受信パケットのHEXダンプを表示")
	flag.Parse()

	if *barcodeExamplesFlag {
		printBarcodeExamples(os.Stdout)
		return
	}

	if *contrastFlag < -3 || *contrastFlag > 3 {
		log.Fatal("contrast は -3 から 3 の間で指定してください")
	}
	if *copiesFlag < 1 {
		log.Fatal("copies は 1 以上を指定してください")
	}

	textExplicit := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "text" {
			textExplicit = true
		}
	})

	normalizedType := strings.ToLower(strings.TrimSpace(barcodeType))
	isBarcode := normalizedType != "" && normalizedType != "none" && normalizedType != "text"

	var content string
	if !*infoFlag && !*feedFlag && !*cutFlag && !*resetFlag {
		var err error
		content, err = resolveInputText(*textFlag, textExplicit, flag.Args(), isBarcode)
		if err != nil {
			log.Fatal(err)
		}
	}

	// Ctrl-C (SIGINT / SIGTERM) を捕捉し、途中終了時もジョブ終端を送ってバッファ残りを防ぐ
	sigCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	// 1. USBコンテキストの初期化とデバイスのオープン
	ctx := gousb.NewContext()
	defer ctx.Close()

	dev, err := ctx.OpenDeviceWithVIDPID(vendorID, productID)
	if err != nil {
		log.Fatalf("USBデバイスのオープン中にエラーが発生しました: %v", err)
	}
	if dev == nil {
		log.Fatal("TEPRA (0d8a:0103) が見つかりません。電源とUSB接続を確認してください。")
	}
	defer dev.Close()

	_ = dev.SetAutoDetach(true)

	// 2. --info 指定時はコントロール転送でステータスを取得して終了
	if *infoFlag {
		devID, err := getDeviceID(dev)
		if err != nil {
			fmt.Printf("Device ID取得警告: %v\n", err)
		} else {
			fmt.Printf("Device ID : %s\n", devID)
		}

		tw, rawStatus, err := getTapeWidthMm(dev)
		if err != nil {
			fmt.Printf("Status取得警告: %v\n", err)
		} else {
			fmt.Printf("Raw Status: %x\n", rawStatus)
			fmt.Printf("Tape Width: %d mm\n", tw)
		}
		return
	}

	// 3. インターフェースとIN/OUT両エンドポイントの取得
	intf, done, err := dev.DefaultInterface()
	if err != nil {
		log.Fatalf("USBインターフェースの取得に失敗しました: %v", err)
	}
	defer done()

	var outEp *gousb.OutEndpoint
	var inEp *gousb.InEndpoint
	for _, epDesc := range intf.Setting.Endpoints {
		if epDesc.Direction == gousb.EndpointDirectionOut && outEp == nil {
			outEp, err = intf.OutEndpoint(epDesc.Number)
			if err != nil {
				log.Fatalf("OUTエンドポイントの初期化に失敗しました: %v", err)
			}
		}
		if epDesc.Direction == gousb.EndpointDirectionIn && inEp == nil {
			inEp, err = intf.InEndpoint(epDesc.Number)
			if err != nil && *debugFlag {
				fmt.Printf("DEBUG INエンドポイント取得警告: %v\n", err)
			}
		}
	}
	if outEp == nil {
		log.Fatal("OUTエンドポイントが見つかりません")
	}

	// 4. --reset 指定時は未完了ページ・ジョブの終端コードを送出し、USBポートをリセット
	if *resetFlag {
		fmt.Println("プリンタの未完了バッファ破棄とUSBリセットを実行します...")
		_ = sendDataCtx(context.Background(), outEp, []byte{0x0c}, 3*time.Second, *debugFlag)
		_ = sendDataCtx(context.Background(), outEp, cmdJobTerminate, 3*time.Second, *debugFlag)
		time.Sleep(300 * time.Millisecond)
		drainInEndpoint(inEp, 80*time.Millisecond, *debugFlag, "reset-drain")
		if err := dev.Reset(); err != nil && *debugFlag {
			fmt.Printf("DEBUG dev.Reset警告: %v\n", err)
		}
		fmt.Println("初期化が完了しました。")
		return
	}

	// 前回ジョブの未読ステータスパケットがあれば開始前に一度だけ排出
	drainInEndpoint(inEp, 50*time.Millisecond, *debugFlag, "pre-drain")

	// ジョブ開始前のアイドル時ポートステータス(8バイト)を取得
	detectedWidth, preStatus, statusErr := getTapeWidthMm(dev)
	if *debugFlag && statusErr == nil {
		fmt.Printf("DEBUG pre-job status: %x\n", preStatus)
	}

	// 5. --feed (テープ送り) または --cut (テープカット) の単体動作
	if *feedFlag {
		fmt.Println("テープ送りを実行します...")
		listener := startInListener(inEp, *debugFlag)
		if err := sendDataCtx(sigCtx, outEp, []byte{0x1b, 0x7b, 0x04, 0x2b, 0x00, 0x2b, 0x7d}, usbWriteTimeout, *debugFlag); err != nil {
			listener.stop()
			log.Fatal(err)
		}
		if !*noWaitFlag {
			waitJobFinished(sigCtx, dev, listener, preStatus, 1800*time.Millisecond, *debugFlag)
		}
		listener.stop()
		drainInEndpoint(inEp, 60*time.Millisecond, *debugFlag, "post-feed")
		return
	}

	if *cutFlag {
		fmt.Println("テープカットを実行します...")
		listener := startInListener(inEp, *debugFlag)
		if err := sendDataCtx(sigCtx, outEp, []byte{0x1b, 0x7b, 0x04, 0x2b, 0x01, 0x2c, 0x7d}, usbWriteTimeout, *debugFlag); err != nil {
			listener.stop()
			log.Fatal(err)
		}
		if !*noWaitFlag {
			waitJobFinished(sigCtx, dev, listener, preStatus, 2200*time.Millisecond, *debugFlag)
		}
		listener.stop()
		drainInEndpoint(inEp, 60*time.Millisecond, *debugFlag, "post-cut")
		return
	}

	// 6. テープ幅の決定
	tapeWidthMm := *tapeWidthFlag
	if tapeWidthMm <= 0 {
		if statusErr == nil && detectedWidth > 0 {
			tapeWidthMm = detectedWidth
			fmt.Printf("装着テープ幅を自動検出しました: %d mm\n", tapeWidthMm)
		} else {
			tapeWidthMm = 12
			fmt.Printf("テープ幅の自動検出をスキップし、デフォルト値 (%d mm) を使用します\n", tapeWidthMm)
		}
	}

	// 7. 印字画像とラスタデータの作成 (8ビット単位に丸める)
	var tapeHeightPixels int
	if *heightDotsFlag > 0 {
		tapeHeightPixels = (*heightDotsFlag / 8) * 8
	} else {
		tapeHeightPixels = printableDotsForTape(tapeWidthMm, *dpiFlag)
	}
	if tapeHeightPixels < 8 {
		tapeHeightPixels = 8
	}
	dataBytes := tapeHeightPixels / 8

	var img *image.Gray
	if isBarcode {
		img, err = renderBarcodeImage(content, tapeHeightPixels, barcodeOptions{
			barcodeType: normalizedType,
			qrLevel:     *qrLevelFlag,
			barScale:    *barScaleFlag,
			dpi:         *dpiFlag,
			textScale:   *scaleFlag,
			yOffsetPx:   *yOffsetFlag,
			caption:     *captionFlag,
			showText:    *showTextFlag,
			noText:      *noTextFlag,
		})
		if err != nil {
			log.Fatal(err)
		}
	} else {
		img = renderTextImage(content, tapeHeightPixels, *scaleFlag, *yOffsetFlag)
	}

	imgWidth := img.Bounds().Dx()
	rasterData := imageToRasterBytes(img, tapeHeightPixels)

	// 8. カットモードの選択
	var selectedCutCmd []byte
	hasPhysicalCut := true
	switch *cutModeFlag {
	case "none":
		selectedCutCmd = cutModeNone
		hasPhysicalCut = false
	case "half-cut":
		selectedCutCmd = cutModeHalfCut
	case "job-cut":
		selectedCutCmd = cutModeJobCut
	case "job-half-cut":
		selectedCutCmd = cutModeJobHalfCut
	default:
		selectedCutCmd = cutModeCut
	}

	// 9. 印刷データ長・開始オフセットの計算 (pytepraの tepraprint 計算式に準拠)
	// SR520(180dpi)では1ラスタ列 = 1/180 inch (7.0866 dots/mm)、SR920(360dpi)では 1/360 inch (14.1732 dots/mm)
	dotsPerMm := float64(*dpiFlag) / 25.4

	marginDots := 0
	if *marginFlag > 0 {
		marginDots = int(math.Round(float64(*marginFlag) * dotsPerMm))
	}
	offsetUnits := uint16(marginDots)

	endMarginDots := int(math.Round(*endMarginFlag * dotsPerMm))
	minRequiredUnits := marginDots + imgWidth + 2 // ラスタ列が印刷長を超えないよう最低2ドットの余裕を確保

	var lengthUnits uint16
	if *lengthMmFlag < 0 {
		// -length -1 指定時はプリンタ側の自動長制御 (0x0000)
		lengthUnits = 0
	} else if *lengthMmFlag > 0 {
		manualUnits := int(math.Round(float64(*lengthMmFlag) * dotsPerMm))
		if manualUnits < minRequiredUnits {
			manualUnits = minRequiredUnits
		}
		lengthUnits = uint16(manualUnits)
	} else {
		autoUnits := marginDots + imgWidth + endMarginDots
		if autoUnits < minRequiredUnits {
			autoUnits = minRequiredUnits
		}
		lengthUnits = uint16(autoUnits)
	}

	labelLenMm := float64(lengthUnits) / dotsPerMm
	fmt.Printf("印字画像生成完了: 横 %d px x 縦 %d px (ラベル長: 約 %.1f mm, %d dpi)\n", imgWidth, tapeHeightPixels, labelLenMm, *dpiFlag)

	// 10. 非同期ステータス受信を開始し、pytepra.print_graphic と完全同一のコマンド列を送出
	listener := startInListener(inEp, *debugFlag)
	jobStarted := false

	// Ctrl-C 等で途中中断された場合、プリンタ内部に途中データが残らないよう終端コマンド(0x0c + 0x40)を送って閉じる
	abortAndCleanup := func(cause error) {
		if jobStarted {
			fmt.Fprintln(os.Stderr, "\n転送が中断されたため、ジョブ終端コマンドを送信してプリンタの状態をリセットしています...")
			_ = sendDataCtx(context.Background(), outEp, []byte{0x0c}, 5*time.Second, *debugFlag)
			_ = sendDataCtx(context.Background(), outEp, cmdJobTerminate, 5*time.Second, *debugFlag)
			time.Sleep(500 * time.Millisecond)
		}
		listener.stop()
		drainInEndpoint(inEp, 60*time.Millisecond, *debugFlag, "abort-drain")
		log.Fatalf("印刷中断: %v", cause)
	}

	// (1) テープカットモード指定 (0x1b 0x7b 0x07 0x43 ...)
	if err := sendDataCtx(sigCtx, outEp, selectedCutCmd, usbWriteTimeout, *debugFlag); err != nil {
		abortAndCleanup(err)
	}
	jobStarted = true

	// (2) 印刷濃度指定 (0x1b 0x7b 0x04 0x44 ...)
	contrastCmd, err := validateCmd([]byte{0x1b, 0x7b, 0x04, 0x44, byte(*contrastFlag + 3)})
	if err != nil {
		abortAndCleanup(err)
	}
	if err := sendDataCtx(sigCtx, outEp, contrastCmd, usbWriteTimeout, *debugFlag); err != nil {
		abortAndCleanup(err)
	}

	// (3) 全体設定完了コマンド (0x1b 0x7b 0x03 0x47 0x47 0x7d)
	if err := sendDataCtx(sigCtx, outEp, []byte{0x1b, 0x7b, 0x03, 0x47, 0x47, 0x7d}, usbWriteTimeout, *debugFlag); err != nil {
		abortAndCleanup(err)
	}

	lenBuf := make([]byte, 2)
	binary.LittleEndian.PutUint16(lenBuf, lengthUnits)
	lengthCmd, err := validateCmd([]byte{0x1b, 0x7b, 0x07, 0x4c, lenBuf[0], lenBuf[1], 0x00, 0x00})
	if err != nil {
		abortAndCleanup(err)
	}

	offsetBuf := make([]byte, 2)
	binary.LittleEndian.PutUint16(offsetBuf, offsetUnits)
	offsetCmd, err := validateCmd([]byte{0x1b, 0x7b, 0x05, 0x54, offsetBuf[0], offsetBuf[1]})
	if err != nil {
		abortAndCleanup(err)
	}

	bitsBuf := make([]byte, 2)
	binary.LittleEndian.PutUint16(bitsBuf, uint16(tapeHeightPixels))

	fmt.Println("ラスタデータを送信中...")
	for copyIdx := 0; copyIdx < *copiesFlag; copyIdx++ {
		// (4) 印刷データ長指定 (0x1b 0x7b 0x07 0x4c ...)
		if err := sendDataCtx(sigCtx, outEp, lengthCmd, usbWriteTimeout, *debugFlag); err != nil {
			abortAndCleanup(err)
		}

		// (5) 印刷開始位置オフセット指定 (0x1b 0x7b 0x05 0x54 ...)
		if err := sendDataCtx(sigCtx, outEp, offsetCmd, usbWriteTimeout, *debugFlag); err != nil {
			abortAndCleanup(err)
		}

		// (6) ラスタグラフィックデータ転送 (0x1b 0x2e 0x00 0x0a 0x0a 0x01 ...)
		for i := 0; i < len(rasterData); i += dataBytes {
			if sigCtx.Err() != nil {
				abortAndCleanup(sigCtx.Err())
			}
			chunk := rasterData[i : i+dataBytes]
			linePacket := make([]byte, 0, 9+len(chunk))
			linePacket = append(linePacket, 0x1b, 0x2e, 0x00, 0x0a, 0x0a, 0x01, bitsBuf[0], bitsBuf[1], 0x00)
			linePacket = append(linePacket, chunk...)

			showDebug := *debugFlag && (copyIdx == 0 && i == 0)
			if err := sendDataCtx(sigCtx, outEp, linePacket, usbWriteTimeout, showDebug); err != nil {
				abortAndCleanup(fmt.Errorf("ラスタ送信エラー (offset=%d): %w", i, err))
			}
		}

		// (7) ページ終端コード (0x0c)
		if err := sendDataCtx(sigCtx, outEp, []byte{0x0c}, usbWriteTimeout, *debugFlag); err != nil {
			abortAndCleanup(err)
		}
	}

	// (8) ジョブ終了コマンド (cmd_job_terminate: 0x1b 0x7b 0x03 0x40 0x40 0x7d)
	if err := sendDataCtx(sigCtx, outEp, cmdJobTerminate, usbWriteTimeout, *debugFlag); err != nil {
		abortAndCleanup(err)
	}
	jobStarted = false

	// 11. 物理的な印刷・オートカッター動作が完了して待機状態に戻るまで待つ
	if !*noWaitFlag {
		feedMm := labelLenMm
		if feedMm < float64(imgWidth)/dotsPerMm {
			feedMm = float64(imgWidth) / dotsPerMm
		}
		perCopySec := (feedMm + 8.0) / 14.0
		if hasPhysicalCut {
			perCopySec += 2.2
		}
		totalSec := perCopySec * float64(*copiesFlag)
		if totalSec < 3.0 {
			totalSec = 3.0
		}
		estWait := time.Duration(totalSec * float64(time.Second))

		fmt.Println("印刷およびカット動作の完了を待機中...")
		waitJobFinished(sigCtx, dev, listener, preStatus, estWait, *debugFlag)
	}

	listener.stop()
	drainInEndpoint(inEp, 60*time.Millisecond, *debugFlag, "post-drain")

	fmt.Println("印刷が完了しました。")
}