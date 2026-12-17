// Package web holds the HTTP handlers and template loading. Handlers load and
// render; the rules live in matching and actions.
package web

import (
	"bytes"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"time"

	"github.com/shopspring/decimal"

	"invoice-triage/internal/format"
	webfs "invoice-triage/web"
)

var reasonLabels = map[string]string{
	"DUPLICATE_RECEIPT": "Duplicate receipt",
	"LATE_RECEIPT":      "Late receipt",
	"PARTIAL_RECEIPT":   "Partial receipt",
	"PRICE_MISMATCH":    "Price mismatch",
}

// reasonOrder fixes the order of the filter chips.
var reasonOrder = []string{"DUPLICATE_RECEIPT", "LATE_RECEIPT", "PARTIAL_RECEIPT", "PRICE_MISMATCH"}

var funcs = template.FuncMap{
	"rupees":      func(d decimal.Decimal) string { return format.Rupees(d) },
	"qty":         func(d decimal.Decimal) string { return format.Qty(d) },
	"date":        func(t time.Time) string { return format.Date(t) },
	"ts":          func(t time.Time) string { return t.UTC().Format("2 Jan 2006, 15:04:05 UTC") },
	"reasonLabel": func(code string) string { return reasonLabels[code] },
}

// loadPages parses each page together with the base layout.
func loadPages() (map[string]*template.Template, error) {
	pages := map[string]*template.Template{}
	for _, name := range []string{"queue", "detail", "invoices", "audit"} {
		t, err := template.New("base.html").Funcs(funcs).ParseFS(webfs.FS, "templates/base.html", "templates/"+name+".html")
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		pages[name] = t
	}
	return pages, nil
}

// render executes into a buffer first so a template error becomes a clean 500.
func (s *Server) render(w http.ResponseWriter, page string, data any) {
	var buf bytes.Buffer
	if err := s.pages[page].Execute(&buf, data); err != nil {
		log.Printf("render %s: %v", page, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}
