package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"math"

	"github.com/lumenlanai/kite/kit/jsonx"
)

type reviewImageContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}
type reviewImageResult struct {
	Content []reviewImageContent `json:"content"`
}
type reviewRegion struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

func (a *App) reviewToolReadImage(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct {
		DecisionID string        `json:"decisionId"`
		ImageID    string        `json:"imageId"`
		Region     *reviewRegion `json:"region,omitempty"`
		MaxEdge    int           `json:"max_edge,omitempty"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil || p.DecisionID == "" || p.ImageID == "" {
		return nil, errors.New("invalid_arguments")
	}
	if p.MaxEdge == 0 {
		p.MaxEdge = 1568
	}
	if p.MaxEdge < 512 || p.MaxEdge > 2048 {
		return nil, errors.New("invalid_arguments")
	}
	v, r, e := a.viewReviews.get(ctx, c.Owner, p.DecisionID)
	if e != nil || !viewParticipantOf(c, v) || !a.agentMachineAllowed(c, v.MachineID) {
		return nil, errors.New("not_found")
	}
	if r.ImagesPurged {
		return nil, errors.New("images_purged")
	}
	var sh reviewShot
	key := ""
	kind := "shot"
	for _, it := range r.Shots {
		if it.ID == p.ImageID && it.State == "ok" {
			sh = it
			key = it.ObjectKey
		}
	}
	if key == "" && r.Feedback != nil {
		for _, it := range r.Feedback.Items {
			for _, an := range it.Annotated {
				if an.ImageID == p.ImageID {
					for _, im := range r.Images {
						if im.ID == p.ImageID && im.State == "attached" {
							key = im.ObjectKey
							kind = "annotated"
							for _, shot := range r.Shots {
								if shot.ID == an.ShotID {
									sh = shot
								}
							}
						}
					}
				}
			}
		}
	}
	if key == "" {
		return nil, errors.New("not_found")
	}
	b, e := a.archiveStore.Get(ctx, key)
	if e != nil || len(b) > 6<<20 {
		return nil, errors.New("request_unavailable")
	}
	cfg, _, e := image.DecodeConfig(bytes.NewReader(b))
	if e != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 30_000_000 {
		return nil, errors.New("request_unavailable")
	}
	img, _, e := image.Decode(bytes.NewReader(b))
	if e != nil {
		return nil, errors.New("request_unavailable")
	}
	rect := img.Bounds()
	if p.Region == nil && kind == "annotated" {
		union := image.Rectangle{}
		for _, it := range r.Feedback.Items {
			for _, m := range it.Marks {
				if m.ShotID != sh.ID {
					continue
				}
				mr := image.Rect(m.X, m.Y, m.X+max(m.W, 1), m.Y+max(m.H, 1))
				if m.Kind == "arrow" {
					mr = mr.Union(image.Rect(m.X2, m.Y2, m.X2+1, m.Y2+1))
				}
				for _, pt := range m.Points {
					mr = mr.Union(image.Rect(pt[0], pt[1], pt[0]+1, pt[1]+1))
				}
				union = union.Union(mr)
			}
		}
		if !union.Empty() {
			dx, dy := max(1, union.Dx()/10), max(1, union.Dy()/10)
			rect = image.Rect(union.Min.X-dx, union.Min.Y-dy, union.Max.X+dx, union.Max.Y+dy).Intersect(rect)
		}
	}
	if p.Region != nil {
		q := p.Region
		if q.W <= 0 || q.H <= 0 || q.X < 0 || q.Y < 0 || q.X > rect.Max.X || q.Y > rect.Max.Y || q.W > rect.Max.X-q.X || q.H > rect.Max.Y-q.Y {
			return nil, errors.New("invalid_arguments")
		}
		rect = image.Rect(q.X, q.Y, q.X+q.W, q.Y+q.H)
	}
	scale := math.Min(1, float64(p.MaxEdge)/float64(max(rect.Dx(), rect.Dy())))
	w, h := max(1, int(float64(rect.Dx())*scale)), max(1, int(float64(rect.Dy())*scale))
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.NRGBAModel.Convert(img.At(rect.Min.X+x*rect.Dx()/w, rect.Min.Y+y*rect.Dy()/h))
			out.Set(x, y, c)
		}
	}
	var encoded bytes.Buffer
	if e = jpeg.Encode(&encoded, out, &jpeg.Options{Quality: 85}); e != nil {
		return nil, e
	}
	meta, _ := json.Marshal(map[string]any{"imageId": p.ImageID, "kind": kind, "shotId": sh.ID, "path": sh.Path, "viewport": sh.Viewport, "width": sh.Width, "height": sh.Height, "dpr": sh.DPR, "region": reviewRegion{rect.Min.X, rect.Min.Y, rect.Dx(), rect.Dy()}, "scale": scale})
	return reviewImageResult{Content: []reviewImageContent{{Type: "image", Data: base64.StdEncoding.EncodeToString(encoded.Bytes()), MimeType: "image/jpeg"}, {Type: "text", Text: string(meta)}}}, nil
}
