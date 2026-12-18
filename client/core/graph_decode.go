package core

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const (
	GraphMaxInput  = 256 << 20
	GraphChunkSize = 256 << 10
	graphMaxRecord = 64 << 10
	graphMaxDepth  = 8
)

var graphLabel = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
var graphDecimal = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?$`)
var graphHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// GraphImportLabel checks the first record without consuming an unbounded line.
// Full import validation remains the server's responsibility.
func GraphImportLabel(r io.Reader, label string) (string, error) {
	b, e := bufio.NewReaderSize(r, graphMaxRecord+1).ReadSlice('\n')
	if e != nil && e != io.EOF {
		return "", fmt.Errorf("graph manifest exceeds record limit or cannot be read")
	}
	var m graphManifest
	if e = graphJSON(bytes.TrimSpace(b), &m); e != nil || m.Type != "manifest" || m.Format != "minigw-graph/1" {
		return "", fmt.Errorf("graph input must start with a minigw-graph/1 manifest")
	}
	if !graphLabel.MatchString(m.Revision) {
		return "", fmt.Errorf("invalid manifest revision %q: allowed pattern %s", m.Revision, graphLabel.String())
	}
	if label == "" {
		label = m.Revision
	}
	if !graphLabel.MatchString(label) || label != m.Revision {
		return "", fmt.Errorf("revision %q: expected manifest label %q; allowed pattern %s", label, m.Revision, graphLabel.String())
	}
	return label, nil
}

type GraphCounts struct {
	Entities int `json:"entities"`
	Sources  int `json:"sources"`
	Evidence int `json:"evidence"`
	Edges    int `json:"edges"`
	Values   int `json:"values"`
	Findings int `json:"findings"`
}
type graphManifest struct {
	Type            string            `json:"type"`
	Format          string            `json:"format"`
	Producer        string            `json:"producer"`
	ProducerVersion string            `json:"producer_version"`
	Domain          string            `json:"domain"`
	Revision        string            `json:"revision"`
	SourceRevisions map[string]string `json:"source_revisions"`
	Counts          GraphCounts       `json:"counts"`
}
type graphTypedValue struct {
	Type    string `json:"type"`
	Text    string `json:"text,omitempty"`
	Decimal string `json:"decimal,omitempty"`
	Boolean *bool  `json:"boolean,omitempty"`
}

func (v graphTypedValue) valid() bool {
	switch v.Type {
	case "string":
		return len(v.Text) <= 4096 && v.Decimal == "" && v.Boolean == nil
	case "decimal":
		return len(v.Decimal) <= 128 && graphDecimal.MatchString(v.Decimal) && v.Text == "" && v.Boolean == nil
	case "boolean":
		return v.Boolean != nil && v.Text == "" && v.Decimal == ""
	}
	return false
}

type graphEntity struct {
	Type       string                     `json:"type"`
	Key        string                     `json:"key"`
	Kind       string                     `json:"kind"`
	Label      string                     `json:"label"`
	Source     string                     `json:"source,omitempty"`
	Attributes map[string]graphTypedValue `json:"attributes,omitempty"`
}
type graphSource struct {
	Type         string `json:"type"`
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	Identity     string `json:"identity"`
	Version      string `json:"version"`
	SHA256       string `json:"sha256"`
	Excerpt      string `json:"excerpt,omitempty"`
	NoteID       int64  `json:"note_id,omitempty"`
	NoteRevision int64  `json:"note_revision,omitempty"`
}
type graphEvidence struct {
	Type     string `json:"type"`
	ID       string `json:"id"`
	Source   string `json:"source"`
	Path     string `json:"path,omitempty"`
	LineFrom int    `json:"line_from,omitempty"`
	LineTo   int    `json:"line_to,omitempty"`
	Article  string `json:"article,omitempty"`
	Quote    string `json:"quote,omitempty"`
	Start    *int   `json:"start,omitempty"`
	End      *int   `json:"end,omitempty"`
}
type graphEdge struct {
	Type            string   `json:"type"`
	ID              string   `json:"id"`
	Source          string   `json:"source"`
	Target          string   `json:"target"`
	Kind            string   `json:"kind"`
	ExternalProject string   `json:"external_project,omitempty"`
	Confidence      string   `json:"confidence"`
	Method          string   `json:"method"`
	Evidence        []string `json:"evidence"`
}
type graphValue struct {
	Type      string          `json:"type"`
	Entity    string          `json:"entity"`
	Property  string          `json:"property"`
	Value     graphTypedValue `json:"value"`
	Unit      string          `json:"unit"`
	ValidFrom string          `json:"valid_from"`
	ValidTo   *string         `json:"valid_to"`
	Multiple  bool            `json:"multiple,omitempty"`
	Evidence  string          `json:"evidence"`
}
type graphFinding struct {
	Type     string   `json:"type"`
	ID       string   `json:"id"`
	Entity   string   `json:"entity,omitempty"`
	Edge     string   `json:"edge,omitempty"`
	Rule     string   `json:"rule"`
	Severity string   `json:"severity"`
	Evidence []string `json:"evidence"`
}

func graphText(s string, max int) bool {
	return s != "" && len(s) <= max && utf8.ValidString(s) && norm.NFC.IsNormalString(s) && !strings.ContainsAny(s, "\x00\r\n")
}

// Validate the token tree ourselves before typed decoding: encoding/json otherwise accepts duplicate names.
func graphJSON(b []byte, out any) error {
	if len(b) > graphMaxRecord || !utf8.Valid(b) || !graphUnicode(b) {
		return fmt.Errorf("record size or UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var walk func(int) error
	walk = func(depth int) error {
		t, err := d.Token()
		if err != nil {
			return err
		}
		delim, ok := t.(json.Delim)
		if !ok {
			return nil
		}
		if depth >= graphMaxDepth {
			return fmt.Errorf("nesting limit")
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for d.More() {
				key, e := d.Token()
				if e != nil {
					return e
				}
				k, ok := key.(string)
				if !ok || seen[k] {
					return fmt.Errorf("duplicate or invalid key")
				}
				seen[k] = true
				if e = walk(depth + 1); e != nil {
					return e
				}
			}
		case '[':
			for d.More() {
				if e := walk(depth + 1); e != nil {
					return e
				}
			}
		default:
			return fmt.Errorf("unexpected delimiter")
		}
		_, err = d.Token()
		return err
	}
	if err := walk(0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return fmt.Errorf("trailing JSON")
	}
	d = json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var tree any
	if err := d.Decode(&tree); err != nil {
		return err
	}
	if err := graphFields(tree, reflect.TypeOf(out).Elem()); err != nil {
		return err
	}
	d = json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(out)
}

// JSON escapes must encode Unicode scalar values too; encoding/json replaces lone surrogates silently.
func graphUnicode(b []byte) bool {
	hex4 := func(p []byte) (int, bool) {
		if len(p) < 4 {
			return 0, false
		}
		n := 0
		for _, c := range p[:4] {
			n *= 16
			switch {
			case c >= '0' && c <= '9':
				n += int(c - '0')
			case c >= 'a' && c <= 'f':
				n += int(c-'a') + 10
			case c >= 'A' && c <= 'F':
				n += int(c-'A') + 10
			default:
				return 0, false
			}
		}
		return n, true
	}
	for i := 0; i < len(b); i++ {
		if b[i] != '\\' {
			continue
		}
		i++
		if i >= len(b) {
			return false
		}
		if b[i] != 'u' {
			continue
		}
		n, ok := hex4(b[i+1:])
		if !ok {
			return false
		}
		i += 4
		if n >= 0xdc00 && n <= 0xdfff {
			return false
		}
		if n >= 0xd800 && n <= 0xdbff {
			if i+6 >= len(b) || b[i+1] != '\\' || b[i+2] != 'u' {
				return false
			}
			m, ok := hex4(b[i+3:])
			if !ok || m < 0xdc00 || m > 0xdfff {
				return false
			}
			i += 6
		}
	}
	return true
}

// Require exact schema spelling; encoding/json's case-insensitive struct matching is too permissive here.
func graphFields(value any, t reflect.Type) error {
	if value == nil && t.Kind() != reflect.Pointer && t.Kind() != reflect.Map && t.Kind() != reflect.Slice && t.Kind() != reflect.Interface {
		return fmt.Errorf("null scalar or object")
	}

	if t.Kind() == reflect.Pointer {
		if value == nil {
			return nil
		}
		return graphFields(value, t.Elem())
	}
	switch t.Kind() {
	case reflect.Struct:
		obj, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("object required")
		}
		fields := map[string]reflect.Type{}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			tag := strings.Split(f.Tag.Get("json"), ",")
			name := tag[0]
			fields[name] = f.Type
			required := len(tag) == 1
			if t == reflect.TypeOf(graphTypedValue{}) && name != "type" {
				required = map[string]string{"string": "text", "decimal": "decimal", "boolean": "boolean"}[fmt.Sprint(obj["type"])] == name
			}
			if v, present := obj[name]; required && (!present || v == nil && (f.Type.Kind() == reflect.Slice || f.Type.Kind() == reflect.Map)) {
				return fmt.Errorf("required field %s", name)
			}
		}
		for k, v := range obj {
			ft, ok := fields[k]
			if !ok {
				return fmt.Errorf("unknown schema field")
			}
			if e := graphFields(v, ft); e != nil {
				return e
			}
		}
	case reflect.Map:
		if obj, ok := value.(map[string]any); ok {
			for _, v := range obj {
				if e := graphFields(v, t.Elem()); e != nil {
					return e
				}
			}
		}
	case reflect.Slice:
		if a, ok := value.([]any); ok {
			for _, v := range a {
				if e := graphFields(v, t.Elem()); e != nil {
					return e
				}
			}
		}
	}
	return nil
}
