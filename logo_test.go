package main

import (
	"encoding/base64"
	"strings"
	"testing"
)

// One logo (assets/logo.svg) for CPA's plugin list, the panel header, the
// sign-in dialog and the browser tab.
func TestLogoIsUsedEverywhere(t *testing.T) {
	const prefix = "data:image/svg+xml;base64,"
	if !strings.HasPrefix(pluginLogo, prefix) {
		t.Fatalf("logo %.40q is not an SVG data URL", pluginLogo)
	}
	svg, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(pluginLogo, prefix))
	if err != nil {
		t.Fatal(err)
	}
	if s := string(svg); !strings.HasPrefix(s, "<svg ") || !strings.HasSuffix(s, "</svg>") || strings.ContainsAny(s, "\r\n") {
		t.Fatalf("logo SVG is not compacted: %q", s)
	}
	if meta := object(newRuntime().registration(maxSchema)["metadata"]); meta["Logo"] != pluginLogo {
		t.Fatal("plugin.register does not report the logo")
	}
	page := string(panelPage)
	markup := page
	if i := strings.Index(page, "<script>"); i >= 0 {
		markup = page[:i]
	}
	if strings.Contains(markup, "{{") {
		t.Fatal("panel markup has an unfilled placeholder")
	}
	if n := strings.Count(markup, `"`+pluginLogo+`"`); n != 3 {
		t.Fatalf("panel uses the logo %d times, want 3 (tab icon, header, sign-in dialog)", n)
	}
}
