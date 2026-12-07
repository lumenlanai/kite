package gitremote

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	RepoPathCredentials  = "credentials"
	RepoPathOtherService = "other_service"
	RepoPathUnrecognized = "unrecognized"
	RepoPathShape        = "path_shape"
)

var repoScheme = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9+.-]*)://`)

type repoAddress struct {
	host, port, path string
	ssh, credentials bool
}

// RepoPathFor 把仓库路径或克隆地址归一成所选 Git 服务上的仓库路径。
func RepoPathFor(input, serviceType, serviceBaseURL string) (path, problem string, sshForm bool) {
	input = strings.TrimSpace(input)
	if strings.ContainsAny(input, "?#") || windowsDrivePath.MatchString(input) {
		return "", RepoPathUnrecognized, false
	}
	addr, isAddress := splitRepoAddress(input)
	base, _ := splitRepoAddress(strings.TrimSpace(serviceBaseURL))
	path = input
	if isAddress {
		if addr.credentials {
			return "", RepoPathCredentials, addr.ssh
		}
		if addr.host == "" {
			return "", RepoPathUnrecognized, addr.ssh
		}
		if addr.host != base.host || (!addr.ssh && addr.port != base.port) {
			return "", RepoPathOtherService, addr.ssh
		}
		prefix := strings.TrimRight(base.path, "/")
		if prefix != "" && addr.path != prefix && !strings.HasPrefix(addr.path, prefix+"/") {
			return "", RepoPathOtherService, addr.ssh
		}
		path = strings.TrimPrefix(addr.path, prefix)
	} else {
		head, _, _ := strings.Cut(strings.TrimLeft(path, "/"), "/")
		host, _, _ := splitRepoAuthority(head)
		if host != "" && host == base.host {
			return "", RepoPathUnrecognized, false
		}
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	if !validRepoPathSegments(path, serviceType) {
		return "", RepoPathShape, addr.ssh
	}
	return path, "", false
}

// CarriesRepoCredentials 检查地址的 authority，供登记时检查 displayName。
func CarriesRepoCredentials(input string) bool {
	addr, _ := splitRepoAddress(strings.TrimSpace(input))
	return addr.credentials
}

func splitRepoAddress(input string) (repoAddress, bool) {
	if match := repoScheme.FindStringSubmatch(input); match != nil {
		scheme := strings.ToLower(match[1])
		rest := input[len(match[0]):]
		authority, path, hasSlash := strings.Cut(rest, "/")
		if hasSlash {
			path = "/" + path
		}
		ssh := scheme == "ssh" || scheme == "git+ssh"
		if scheme != "http" && scheme != "https" && !ssh {
			return repoAddress{}, true
		}
		userinfo := authorityUserinfo(rest)
		if at := strings.LastIndexByte(authority, '@'); at >= 0 {
			if !ssh || strings.Contains(userinfo, ":") {
				return repoAddress{ssh: ssh, credentials: true}, true
			}
			authority = authority[at+1:]
		}
		host, port, valid := splitRepoAuthority(authority)
		if !valid {
			return repoAddress{ssh: ssh}, true
		}
		switch {
		case port == "" && scheme == "http":
			port = "80"
		case port == "" && scheme == "https":
			port = "443"
		}
		return repoAddress{host: host, port: port, path: path, ssh: ssh}, true
	}
	if strings.HasPrefix(strings.ToLower(input), "file:") {
		return repoAddress{}, true
	}
	match := scpLikeRemote.FindStringSubmatch(input)
	if match == nil {
		return repoAddress{}, false
	}
	user, authority, path := match[1], match[2], match[3]
	port, rest, hasSlash := strings.Cut(path, "/")
	if hasSlash && repoPortDigits(port) {
		if user != "" {
			return repoAddress{credentials: true}, true
		}
		host, port, valid := splitRepoAuthority(authority + ":" + port)
		if !valid {
			return repoAddress{}, true
		}
		return repoAddress{host: host, port: port, path: "/" + rest}, true
	}
	if strings.Contains(user, ":") {
		return repoAddress{ssh: true, credentials: true}, true
	}
	host, _, valid := splitRepoAuthority(authority)
	if !valid {
		return repoAddress{ssh: true}, true
	}
	return repoAddress{host: host, path: "/" + path, ssh: true}, true
}

func splitRepoAuthority(authority string) (host, port string, valid bool) {
	var hasPort bool
	if strings.HasPrefix(authority, "[") {
		var rest string
		var closed bool
		host, rest, closed = strings.Cut(authority[1:], "]")
		if !closed || (rest != "" && !strings.HasPrefix(rest, ":")) {
			return "", "", false
		}
		port, hasPort = strings.CutPrefix(rest, ":")
	} else {
		host, port, hasPort = strings.Cut(authority, ":")
	}
	if host == "" || strings.ContainsAny(host, "[]@\\%") || strings.IndexFunc(host, repoPathWhitespace) >= 0 {
		return "", "", false
	}
	if hasPort {
		if !repoPortDigits(port) {
			return "", "", false
		}
		port = strings.TrimLeft(port, "0")
		if port == "" {
			port = "0"
		}
	}
	return strings.ToLower(host), port, true
}

func repoPortDigits(port string) bool {
	return port != "" && strings.IndexFunc(port, func(c rune) bool { return c < '0' || c > '9' }) < 0
}

func repoPathWhitespace(c rune) bool {
	return c <= ' ' || c == '\x7f' || unicode.IsSpace(c)
}

func validRepoPathSegments(path, serviceType string) bool {
	if utf8.RuneCountInString(path) > 256 {
		return false
	}
	parts := strings.Split(path, "/")
	switch serviceType {
	case "gitea":
		if len(parts) != 2 {
			return false
		}
	case "gitlab":
		if len(parts) < 2 || len(parts) > 32 {
			return false
		}
	default:
		return false
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || utf8.RuneCountInString(part) > 128 ||
			strings.HasSuffix(part, ".git") || strings.ContainsAny(part, "\\%?#") ||
			strings.IndexFunc(part, repoPathWhitespace) >= 0 {
			return false
		}
	}
	return true
}
