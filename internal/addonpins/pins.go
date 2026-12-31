// Package addonpins defines the releases used to migrate existing operations connections.
package addonpins

type Pin struct {
	Name          string
	Version       string
	ReleaseSHA256 string
	// Source is the release source expected when pinning the package
	// ("official" for directory plugins, "builtin" for shipped apps).
	Source string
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

// NotifyOfficial pins the released digests of the three notification plugin
// packages; the official signature, name and version are verified as well.
var NotifyOfficial = []Pin{
	{Name: "feishu", Version: "1.0.0", ReleaseSHA256: "65aa5bc357ecdb5a6b4ace32ddde4f8d0517b5e3adbc7805331909ab4e1ef826", Source: "official"},
	{Name: "wecom", Version: "1.0.0", ReleaseSHA256: "1bdd9bfd86824191558770cc41ea208e71cc5229ed57f7e1a6eb11f136d09c9c", Source: "official"},
	{Name: "dingtalk", Version: "1.0.0", ReleaseSHA256: "6935df309244ab4de379be33d4f3571c95b1dce33d5f4faef3b9b340680dd0e2", Source: "official"},
}

var Official = []Pin{
	{Name: "postmark", Version: "1.0.0", ReleaseSHA256: "459494eccd76a98b2f565c8bfbccc4b26c1beb0e0add2bb3c8b381cbf0fbf882", Source: "official"},
	{Name: "aliyun", Version: "1.0.0", ReleaseSHA256: "bb8029fb682a11a22d4e7e48b3130df1c84b40b244eef37773f017d9cb979f35", Source: "official"},
	{Name: "volcengine", Version: "1.0.0", ReleaseSHA256: "560c305924582be1d6b3c219b92c75d89b1b33f8efaa845bbb57751986570ad8", Source: "official"},
	{Name: "cloudflare", Version: "1.0.0", ReleaseSHA256: "e2b30d1e6961c609e2cacae349398b664c2e28e0ac0c70db880d5706f74cca86", Source: "official"},
	{Name: "github", Version: "1.0.0", ReleaseSHA256: "38b18caff44f475ace2d4a74450a96805035b15409ef56c5423b9db5e609c628", Source: "official"},
}

// Apps pins the built-in app packages shipped with the server release
// (debug-pages, cloud-computers, action-insights). Their summaries are filled in
// once the candidate release has been listed in the plugin directory; every
// entry expects the "builtin" source.
var Apps = []Pin{}
