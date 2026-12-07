package daemon

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

// 真机门：随消息附的图片以 ACP image 块送给真 DSH，支持图片的模型真的看到了它。
// 纯红底图 → 模型应回答 red。握手必须声明过图片能力（默认模型 deepseek-flash 支持图片）。
func TestRealCLI_DSH_ImagePrompt(t *testing.T) {
	requireRealCLI(t)
	if !dshRealEnabled(t, true) {
		return
	}
	r := newDSHReal(t, "read-only")
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for x := 0; x < 64; x++ {
		for y := 0; y < 64; y++ {
			img.Set(x, y, color.RGBA{R: 255, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(r.workspace, "red.png")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := r.s.Submit("Do not use tools. The attached image is a single solid color. Reply with only that color's English name in lowercase.",
		[]wire.DeliverAttachment{{Path: path, Name: "red.png", Mime: "image/png", Size: int64(buf.Len())}})
	if err != nil {
		t.Fatalf("Submit failed: %T", err)
	}
	// finish 已断言这条消息真送达：连接收不了图片时，文字照样要送到（图片退回文件链接），
	// 绝不能因为带了图整条被拒（7694cfaab 之后的生产缺陷：-32602 inline image prompts were not advertised）。
	text := r.finish(id)
	r.s.mu.Lock()
	advertised := r.s.imageAdvertised
	r.s.mu.Unlock()
	if !advertised {
		// 收不了图片的连接要如实交出「这个对话发不了图片」，网页据此在发送前说明。
		if conn := r.s.imageConn(); conn == nil || *conn {
			t.Fatal("连接没有声明图片能力，却没有报告 imageConn=false")
		}
		t.Log("DSH 未声明图片能力：已核实消息照常送达、连接如实报告发不了图片")
		return
	}
	if !strings.Contains(strings.ToLower(text), "red") {
		t.Fatal("模型没有读到图片内容（应回答 red）")
	}
}
