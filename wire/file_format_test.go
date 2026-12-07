package wire

import (
	"os"
	"reflect"
	"regexp"
	"testing"
)

var (
	tsFormatTable = regexp.MustCompile(`(?s)export const FILE_FORMAT_TABLE[^=]*=\s*\[(.*?)\n\]`)
	tsFormatRow   = regexp.MustCompile(`\{\s*format:\s*'([a-z]+)',\s*exts:\s*\[([^\]]*)\]\s*\}`)
	tsQuoted      = regexp.MustCompile(`'([^']*)'`)
)

// Go 的格式表与网页 util/fileFormat.ts 逐行一致（同序、同扩展名）。
func TestFileFormatTableMatchesWeb(t *testing.T) {
	raw, err := os.ReadFile("../web/src/util/fileFormat.ts")
	if err != nil {
		t.Fatal(err)
	}
	m := tsFormatTable.FindSubmatch(raw)
	if m == nil {
		t.Fatal("fileFormat.ts 里没有 FILE_FORMAT_TABLE")
	}
	type row struct {
		Format string
		Exts   []string
	}
	var web []row
	for _, r := range tsFormatRow.FindAllStringSubmatch(string(m[1]), -1) {
		var exts []string
		for _, q := range tsQuoted.FindAllStringSubmatch(r[2], -1) {
			exts = append(exts, q[1])
		}
		web = append(web, row{r[1], exts})
	}
	var goRows []row
	for _, r := range fileFormatTable {
		goRows = append(goRows, row{r.Format, r.Exts})
	}
	if !reflect.DeepEqual(web, goRows) {
		t.Fatalf("格式表不一致：\n  fileFormat.ts %v\n  Go            %v", web, goRows)
	}
}

func TestFileFormatOf(t *testing.T) {
	for name, want := range map[string]string{
		"季度汇报.PPTX": FileFormatSlides, "/a/b c/报告 v2.docx": FileFormatWord, `C:\x\y.xlsx`: FileFormatSheet,
		"README": FileFormatFile, ".bashrc": FileFormatFile, "a.": FileFormatFile, "x.unknown": FileFormatFile,
		"chart.html": FileFormatWeb, "a.tar.gz": FileFormatArchive,
	} {
		if got := FileFormatOf(name); got != want {
			t.Errorf("FileFormatOf(%q) = %q; want %q", name, got, want)
		}
	}
	if FileFormatOfExt("x.unknown") != "" {
		t.Fatal("FileFormatOfExt 认不出时应回空")
	}
}
