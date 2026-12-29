// Package addonpins defines the releases used to migrate existing operations connections.
package addonpins

type Pin struct {
	Name          string
	Version       string
	ReleaseSHA256 string
}

// NotifyProviderPin maps a legacy group-bot provider to the official
// notification plugin package that replaces it.
func NotifyProviderPin(provider string) (Pin, bool) {
	for _, pin := range NotifyOfficial {
		if pin.Name == provider {
			return pin, true
		}
	}
	return Pin{}, false
}

// NotifyOfficial lists the three notification plugin packages. Their released
// digests are pinned here when published; an empty digest still requires a
// verified official signature and the matching name and version.
var NotifyOfficial = []Pin{
	{Name: "feishu", Version: "1.0.0"},
	{Name: "wecom", Version: "1.0.0"},
	{Name: "dingtalk", Version: "1.0.0"},
}

var Official = []Pin{
	{Name: "postmark", Version: "1.0.0", ReleaseSHA256: "459494eccd76a98b2f565c8bfbccc4b26c1beb0e0add2bb3c8b381cbf0fbf882"},
	{Name: "aliyun", Version: "1.0.0", ReleaseSHA256: "bb8029fb682a11a22d4e7e48b3130df1c84b40b244eef37773f017d9cb979f35"},
	{Name: "volcengine", Version: "1.0.0", ReleaseSHA256: "560c305924582be1d6b3c219b92c75d89b1b33f8efaa845bbb57751986570ad8"},
	{Name: "cloudflare", Version: "1.0.0", ReleaseSHA256: "e2b30d1e6961c609e2cacae349398b664c2e28e0ac0c70db880d5706f74cca86"},
	{Name: "github", Version: "1.0.0", ReleaseSHA256: "38b18caff44f475ace2d4a74450a96805035b15409ef56c5423b9db5e609c628"},
}
