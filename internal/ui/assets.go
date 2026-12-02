package ui

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"html"
	"io/fs"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"excellens/internal/formats"
	"excellens/internal/i18n"
)

// Files embeds the self-contained local browser interface.
//
//go:embed web/*.html web/dist/*.js web/*.css web/*.svg
var Files embed.FS

// Index injects the same registry used by native entry points. JSON is emitted
// with HTML escaping, and the token is generated internally as hexadecimal.
func Index(token string) ([]byte, error) {
	return IndexWithLayout(token, false, 0)
}

func IndexWithLayout(token string, ribbon bool, cacheEpoch uint64) ([]byte, error) {
	return IndexLocalized(token, ribbon, cacheEpoch, i18n.Default)
}

func IndexLocalized(token string, ribbon bool, cacheEpoch uint64, locale i18n.Locale) ([]byte, error) {
	page, err := indexPage(locale)
	if err != nil {
		return nil, err
	}
	return page.render("__APP_TOKEN__", html.EscapeString(token),
		"__RIBBON_LAYOUT__", strconv.FormatBool(ribbon), "__CACHE_EPOCH__", strconv.FormatUint(cacheEpoch, 10)), nil
}

var indexFormatConfig = sync.OnceValues(func() (string, error) {
	config, err := json.Marshal(struct {
		Extensions     []string                  `json:"extensions"`
		Sources        map[string]formats.Source `json:"sources"`
		LargeDataRows  int                       `json:"largeDataRows"`
		QueryTempBytes int64                     `json:"queryTempBytes"`
		RichText       struct {
			CellRuns int `json:"cellRuns"`
			ViewRuns int `json:"viewRuns"`
		} `json:"richText"`
		Clipboard            formats.ClipboardLimits        `json:"clipboard"`
		ReconcileRecordBytes int                            `json:"reconcileRecordBytes"`
		Printing             formats.PrintingLimits         `json:"printing"`
		Record               formats.RecordCardLimits       `json:"record"`
		CellExplanation      formats.CellExplanationLimits  `json:"cellExplanation"`
		Profile              formats.ProfileLimits          `json:"profile"`
		Clustering           formats.ClusteringLimits       `json:"clustering"`
		Composition          formats.CompositionLimits      `json:"composition"`
		SelectionQuick       formats.SelectionQuickLimits   `json:"selectionQuick"`
		ChartExport          formats.ChartExportLimits      `json:"chartExport"`
		Transpose            formats.TransposeLimits        `json:"transpose"`
		Snapshots            formats.SnapshotLimits         `json:"snapshots"`
		Editing              formats.EditLimits             `json:"editing"`
		RelationExports      []formats.RelationExportOption `json:"relationExports"`
		TaskRecovery         struct {
			Tasks int `json:"tasks"`
		} `json:"taskRecovery"`
		Catalogue struct {
			PageRows    int `json:"pageRows"`
			SearchBytes int `json:"searchBytes"`
		} `json:"catalogue"`
		DataRules struct {
			PageRows int `json:"pageRows"`
		} `json:"dataRules"`
		AnalysisTree struct {
			Nodes    int `json:"nodes"`
			Bytes    int `json:"bytes"`
			PageRows int `json:"pageRows"`
			Active   int `json:"active"`
		} `json:"analysisTree"`
	}{Extensions: formats.Extensions(), Sources: formats.Sources(), LargeDataRows: formats.LargeDataRows, QueryTempBytes: formats.MaxQueryTempBytes,
		RichText: struct {
			CellRuns int `json:"cellRuns"`
			ViewRuns int `json:"viewRuns"`
		}{formats.MaxCellRichRuns, formats.RichViewRuns},
		Clipboard:            formats.Clipboard(),
		ReconcileRecordBytes: formats.ReconcileRecordBytes,
		Printing:             formats.Printing(),
		Record:               formats.RecordCard(),
		CellExplanation:      formats.CellExplanation(),
		Profile:              formats.Profile(),
		Clustering:           formats.Clustering(),
		Composition:          formats.Composition(),
		SelectionQuick:       formats.SelectionQuick(),
		ChartExport:          formats.ChartExport(),
		Transpose:            formats.Transpose(),
		Snapshots:            formats.Snapshots(),
		Editing:              formats.Editing(),
		RelationExports:      formats.RelationExports(),
		TaskRecovery: struct {
			Tasks int `json:"tasks"`
		}{formats.CheckpointTasks},
		Catalogue: struct {
			PageRows    int `json:"pageRows"`
			SearchBytes int `json:"searchBytes"`
		}{formats.CataloguePageRows, formats.CatalogueSearchBytes},
		DataRules: struct {
			PageRows int `json:"pageRows"`
		}{formats.DataRulePageRows},
		AnalysisTree: struct {
			Nodes    int `json:"nodes"`
			Bytes    int `json:"bytes"`
			PageRows int `json:"pageRows"`
			Active   int `json:"active"`
		}{formats.AnalysisTreeBrowserNodes, formats.AnalysisTreeBrowserBytes, formats.AnalysisTreePageRows, formats.AnalysisTreeActiveTasks}})
	return string(config), err
})

const cssBundleName = "app-bundle.css"

var indexStylesheetLinkRe = regexp.MustCompile(`<link rel="stylesheet" href="/assets/([^"/\\]+\.css)">`)

type embeddedAssetCatalog struct {
	tags        map[string]string
	urls        *strings.Replacer
	bundleCSS   []byte
	bundleETag  string
	bundleBlock string
}

// The index names the exact bytes it uses. Unversioned URLs (including CSS
// image references and local clients) revalidate on each use.
var assetCatalog = sync.OnceValue(func() embeddedAssetCatalog {
	tags := make(map[string]string)
	var urls []string
	register := func(dir string, allowed ...string) {
		entries, _ := Files.ReadDir(dir)
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			ext := path.Ext(name)
			match := false
			for _, want := range allowed {
				if ext == want {
					match = true
					break
				}
			}
			if !match {
				continue
			}
			data, err := Files.ReadFile(dir + "/" + name)
			if err != nil {
				continue
			}
			digest := sha256.Sum256(data)
			hash := hex.EncodeToString(digest[:])
			tags[name] = `"` + hash + `"`
			url := "/assets/" + name
			urls = append(urls, url+`"`, url+"?v="+hash+`"`)
		}
	}
	register("web", ".css", ".svg")
	register("web/dist", ".js")

	var bundleCSS []byte
	var bundleETag string
	var bundleBlock string
	if indexRaw, err := Files.ReadFile("web/index.html"); err == nil {
		if head, _, found := strings.Cut(string(indexRaw), "</head>"); found {
			matches := indexStylesheetLinkRe.FindAllStringSubmatchIndex(head, -1)
			contiguous := len(matches) > 0
			for i := 1; i < len(matches); i++ {
				if strings.TrimSpace(head[matches[i-1][1]:matches[i][0]]) != "" {
					contiguous = false
					break
				}
			}
			if contiguous {
				var buf bytes.Buffer
				ok := true
				for _, m := range matches {
					data, readErr := Files.ReadFile("web/" + head[m[2]:m[3]])
					if readErr != nil {
						ok = false
						break
					}
					if buf.Len() > 0 && buf.Bytes()[buf.Len()-1] != '\n' {
						buf.WriteByte('\n')
					}
					buf.Write(data)
				}
				if ok && buf.Len() > 0 {
					bundleCSS = buf.Bytes()
					digest := sha256.Sum256(bundleCSS)
					hash := hex.EncodeToString(digest[:])
					bundleETag = `"` + hash + `"`
					tags[cssBundleName] = bundleETag
					url := "/assets/" + cssBundleName
					urls = append(urls, url+`"`, url+"?v="+hash+`"`)
					bundleBlock = head[matches[0][0]:matches[len(matches)-1][1]]
				}
			}
		}
	}

	return embeddedAssetCatalog{
		tags:        tags,
		urls:        strings.NewReplacer(urls...),
		bundleCSS:   bundleCSS,
		bundleETag:  bundleETag,
		bundleBlock: bundleBlock,
	}
})

// Asset names come from embedded production files rather than a second manual
// filename list in the HTTP layer. Test scripts and arbitrary paths are denied.
func ReadAsset(name string) ([]byte, string, error) {
	data, contentType, _, err := ReadAssetWithETag(name)
	return data, contentType, err
}

// ReadAssetWithETag returns the embedded asset bytes, MIME type, and a strong
// ETag derived from the asset's SHA-256 digest.
func ReadAssetWithETag(name string) ([]byte, string, string, error) {
	if name == "" || strings.ContainsAny(name, "/\\") {
		return nil, "", "", fs.ErrNotExist
	}
	if name == cssBundleName {
		cat := assetCatalog()
		if len(cat.bundleCSS) == 0 {
			return nil, "", "", fs.ErrNotExist
		}
		return bytes.Clone(cat.bundleCSS), "text/css; charset=utf-8", cat.bundleETag, nil
	}
	var contentType string
	var filePath string
	switch path.Ext(name) {
	case ".js":
		contentType = "text/javascript; charset=utf-8"
		filePath = "web/dist/" + name
	case ".css":
		contentType = "text/css; charset=utf-8"
		filePath = "web/" + name
	case ".svg":
		contentType = "image/svg+xml"
		filePath = "web/" + name
	default:
		return nil, "", "", fs.ErrNotExist
	}
	data, err := Files.ReadFile(filePath)
	if err != nil {
		return nil, "", "", err
	}
	cat := assetCatalog()
	return data, contentType, cat.tags[name], nil
}
