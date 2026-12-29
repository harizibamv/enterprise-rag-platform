package handler

import (
	"bytes"
	_ "embed"
	"html/template"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/labstack/echo/v4"
	"gopkg.in/yaml.v3"
)

//go:embed openapi.yaml
var spec []byte

func OpenAPI(c echo.Context) error { return c.Blob(http.StatusOK, "application/yaml", spec) }

type operation struct {
	Method, Path string
	Summary      string `yaml:"summary"`
	Description  string `yaml:"description"`
	Responses    map[string]struct {
		Description string `yaml:"description"`
	} `yaml:"responses"`
}

// Operations lists what the specification describes.
func Operations() ([]operation, error) {
	var doc struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(spec, &doc); err != nil {
		return nil, err
	}
	var out []operation
	for path, methods := range doc.Paths {
		for method, node := range methods {
			if method == "parameters" {
				continue
			}
			op := operation{Method: strings.ToUpper(method), Path: path}
			if err := node.Decode(&op); err != nil {
				return nil, err
			}
			out = append(out, op)
		}
	}
	slices.SortFunc(out, func(a, b operation) int { return strings.Compare(a.Path+a.Method, b.Path+b.Method) })
	return out, nil
}

// The page has no scripts and loads nothing from other sites.
var docsPage = template.Must(template.New("docs").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>Enterprise RAG Platform API</title>
<style>body{font:16px/1.5 system-ui,sans-serif;max-width:52rem;margin:2rem auto;padding:0 1rem;color:#1c2430}h2{font-size:1rem;margin:2rem 0 .25rem}code{font-size:.95em}b{display:inline-block;min-width:4.5rem}p,ul{margin:.25rem 0}</style></head>
<body><h1>Enterprise RAG Platform API</h1><p>Full specification: <a href="/openapi.yaml">openapi.yaml</a></p>
{{range .}}<h2><b>{{.Method}}</b> <code>{{.Path}}</code></h2><p>{{.Summary}}</p>{{with .Description}}<p>{{.}}</p>{{end}}<ul>{{range $code, $r := .Responses}}<li>{{$code}}: {{$r.Description}}</li>{{end}}</ul>
{{end}}</body></html>`))

var renderDocs = sync.OnceValues(func() ([]byte, error) {
	ops, err := Operations()
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	err = docsPage.Execute(&b, ops)
	return b.Bytes(), err
})

func Docs(c echo.Context) error {
	page, err := renderDocs()
	if err != nil {
		return err
	}
	return c.HTMLBlob(http.StatusOK, page)
}
