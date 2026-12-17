// Package addonpins defines the releases used to migrate existing operations connections.
package addonpins

type Pin struct {
	Name          string
	Version       string
	ReleaseSHA256 string
}

var Official = []Pin{
	{Name: "postmark", Version: "1.0.0", ReleaseSHA256: ""},
	{Name: "aliyun", Version: "1.0.0", ReleaseSHA256: ""},
	{Name: "volcengine", Version: "1.0.0", ReleaseSHA256: ""},
	{Name: "cloudflare", Version: "1.0.0", ReleaseSHA256: ""},
	{Name: "github", Version: "1.0.0", ReleaseSHA256: ""},
}
