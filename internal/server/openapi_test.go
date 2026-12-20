package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/jiuhunwl/short_videos/docs"
)

func TestOpenAPISpecEndpoints(t *testing.T) {
	if len(docs.OpenAPIYAML) == 0 {
		t.Fatal("docs.OpenAPIYAML must not be empty")
	}

	// Verify embedded bytes match docs/openapi.yaml on disk byte-for-byte.
	diskPath := filepath.Join("..", "..", "docs", "openapi.yaml")
	diskBytes, err := os.ReadFile(diskPath)
	if err != nil {
		t.Fatalf("read %s: %v", diskPath, err)
	}
	if !bytes.Equal(diskBytes, docs.OpenAPIYAML) {
		t.Fatalf("embedded docs.OpenAPIYAML differs from %s on disk", diskPath)
	}

	srv, err := New(Dependencies{
		Config: Config{
			APIKey:       "test-openapi-secret",
			RateLimitRPS: 0,
		},
		Registry: NewDefaultRegistry(nil),
		Logger:   newSilentLogger(),
	})
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}
	h := srv.Handler()

	// Root service info advertises both OpenAPI endpoints.
	rootReq := httptest.NewRequest(http.MethodGet, "/", nil)
	rootReq.Header.Set("X-API-Key", "test-openapi-secret")
	rootRec := httptest.NewRecorder()
	h.ServeHTTP(rootRec, rootReq)
	if rootRec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", rootRec.Code)
	}
	for _, wantEp := range []string{"/openapi.yaml", "/api/v1/openapi.yaml"} {
		if !strings.Contains(rootRec.Body.String(), `"`+wantEp+`"`) {
			t.Errorf("GET / endpoints missing %q: %s", wantEp, rootRec.Body.String())
		}
	}

	for _, ep := range []string{"/openapi.yaml", "/api/v1/openapi.yaml"} {
		t.Run(ep, func(t *testing.T) {
			// 1. GET without X-API-Key succeeds (public metadata spec).
			getReq := httptest.NewRequest(http.MethodGet, ep, nil)
			getRec := httptest.NewRecorder()
			h.ServeHTTP(getRec, getReq)
			if getRec.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d, want 200 (body=%s)", ep, getRec.Code, getRec.Body.String())
			}
			if ct := getRec.Header().Get("Content-Type"); ct != "application/yaml; charset=utf-8" {
				t.Errorf("GET %s Content-Type = %q, want %q", ep, ct, "application/yaml; charset=utf-8")
			}
			if cc := getRec.Header().Get("Cache-Control"); cc != "public, max-age=300" {
				t.Errorf("GET %s Cache-Control = %q, want %q", ep, cc, "public, max-age=300")
			}
			if xcto := getRec.Header().Get("X-Content-Type-Options"); xcto != "nosniff" {
				t.Errorf("GET %s X-Content-Type-Options = %q, want nosniff", ep, xcto)
			}
			if cl := getRec.Header().Get("Content-Length"); cl != strconv.Itoa(len(docs.OpenAPIYAML)) {
				t.Errorf("GET %s Content-Length = %q, want %d", ep, cl, len(docs.OpenAPIYAML))
			}
			if !bytes.Equal(getRec.Body.Bytes(), docs.OpenAPIYAML) {
				t.Errorf("GET %s body does not match docs.OpenAPIYAML", ep)
			}

			// 2. HEAD without X-API-Key returns 200, YAML headers, and empty body.
			headReq := httptest.NewRequest(http.MethodHead, ep, nil)
			headRec := httptest.NewRecorder()
			h.ServeHTTP(headRec, headReq)
			if headRec.Code != http.StatusOK {
				t.Fatalf("HEAD %s status = %d, want 200", ep, headRec.Code)
			}
			if ct := headRec.Header().Get("Content-Type"); ct != "application/yaml; charset=utf-8" {
				t.Errorf("HEAD %s Content-Type = %q, want %q", ep, ct, "application/yaml; charset=utf-8")
			}
			if cc := headRec.Header().Get("Cache-Control"); cc != "public, max-age=300" {
				t.Errorf("HEAD %s Cache-Control = %q, want %q", ep, cc, "public, max-age=300")
			}
			if headRec.Body.Len() != 0 {
				t.Errorf("HEAD %s returned non-empty body (%d bytes)", ep, headRec.Body.Len())
			}

			// 3. POST returns HTTP 405 with Allow header and 3.0 ErrorResponse (data:[]).
			postReq := httptest.NewRequest(http.MethodPost, ep, strings.NewReader("{}"))
			postRec := httptest.NewRecorder()
			h.ServeHTTP(postRec, postReq)
			if postRec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("POST %s status = %d, want 405 (body=%s)", ep, postRec.Code, postRec.Body.String())
			}
			if allow := postRec.Header().Get("Allow"); allow != "GET, HEAD" {
				t.Errorf("POST %s Allow = %q, want %q", ep, allow, "GET, HEAD")
			}
			var errEnv map[string]any
			if err := json.Unmarshal(postRec.Body.Bytes(), &errEnv); err != nil {
				t.Fatalf("POST %s body not valid JSON: %v", ep, err)
			}
			if errEnv["code"] != float64(400) {
				t.Errorf("POST %s code = %v, want 400", ep, errEnv["code"])
			}
			if !strings.Contains(postRec.Body.String(), `"data":[]`) {
				t.Errorf("POST %s expected strict data:[], got %s", ep, postRec.Body.String())
			}

			// 4. OPTIONS CORS preflight returns 204.
			optReq := httptest.NewRequest(http.MethodOptions, ep, nil)
			optRec := httptest.NewRecorder()
			h.ServeHTTP(optRec, optReq)
			if optRec.Code != http.StatusNoContent {
				t.Errorf("OPTIONS %s status = %d, want 204", ep, optRec.Code)
			}
		})
	}
}

func TestOpenAPISpecValidityRefsRoutesAndPlatforms(t *testing.T) {
	docVal, err := parseStrictYAML(string(docs.OpenAPIYAML))
	if err != nil {
		t.Fatalf("parseStrictYAML(docs/openapi.yaml) failed: %v", err)
	}
	doc, ok := docVal.(map[string]any)
	if !ok {
		t.Fatalf("OpenAPI root must be a YAML mapping, got %T", docVal)
	}

	if ver, _ := doc["openapi"].(string); ver != "3.0.3" {
		t.Fatalf("openapi version = %q, want 3.0.3", ver)
	}
	for _, topKey := range []string{"info", "servers", "tags", "paths", "components"} {
		if _, exists := doc[topKey]; !exists {
			t.Fatalf("missing required top-level OpenAPI key %q", topKey)
		}
	}

	// 1. Validate 100% of internal $ref pointers resolve cleanly AND zero orphan/unused components exist.
	refCount := 0
	var checkRefs func(node any, loc string)
	checkRefs = func(node any, loc string) {
		switch v := node.(type) {
		case map[string]any:
			if refRaw, hasRef := v["$ref"]; hasRef {
				refStr, ok := refRaw.(string)
				if !ok || !strings.HasPrefix(refStr, "#/") {
					t.Errorf("%s: invalid $ref %v", loc, refRaw)
					return
				}
				refCount++
				if !resolveJSONPointer(doc, refStr) {
					t.Errorf("%s: dangling $ref %q", loc, refStr)
				}
			}
			for k, child := range v {
				checkRefs(child, loc+"."+k)
			}
		case []any:
			for i, child := range v {
				checkRefs(child, fmt.Sprintf("%s[%d]", loc, i))
			}
		}
	}
	checkRefs(doc, "$")
	if refCount == 0 {
		t.Fatal("expected non-zero $ref entries in OpenAPI spec")
	}

	// Verify raw spec contains zero legacy PHP/compatibility route artifacts.
	rawSpec := string(docs.OpenAPIYAML)
	for _, forbidden := range []string{".php", "svproxyurl", "兼容旧版接口", "Song_V1", "/api/wyy"} {
		if strings.Contains(rawSpec, forbidden) {
			t.Errorf("docs/openapi.yaml must not contain legacy artifact %q", forbidden)
		}
	}

	// 2. Verify strictly the 14 modern Go routes and exact HTTP methods.
	paths, ok := doc["paths"].(map[string]any)
	if !ok {
		t.Fatalf("paths must be a mapping, got %T", doc["paths"])
	}

	// Ensure non-existent or removed legacy paths are NOT documented.
	for _, forbiddenPath := range []string{"/api/v1/health", "/api/sv.php", "/api/svproxyurl.php", "/proxy", "/api/douyin/douyin.php"} {
		if _, bogus := paths[forbiddenPath]; bogus {
			t.Errorf("paths contains forbidden/unregistered route %q", forbiddenPath)
		}
	}

	expectedModernMethods := map[string][]string{
		"/":                                     {"get"},
		"/healthz":                              {"get", "head"},
		"/openapi.yaml":                         {"get", "head"},
		"/api/v1/openapi.yaml":                  {"get", "head"},
		"/api/v1/platforms":                     {"get", "head"},
		"/api/v1/parse":                         {"get", "post"},
		"/api/v1/parse/batch":                   {"post"},
		"/api/v1/parse/{platform}":              {"get", "post"},
		"/api/v1/proxy":                         {"get", "head", "post"},
		"/api/v1/auth/{platform}/qrcode/create": {"get", "post"},
		"/api/v1/auth/{platform}/qrcode/image":  {"get", "head"},
		"/api/v1/auth/{platform}/qrcode/status": {"get", "post"},
		"/api/v1/auth/{platform}/session":       {"get", "head"},
		"/api/v1/auth/{platform}/logout":        {"post", "delete"},
	}

	if len(paths) != len(expectedModernMethods) {
		t.Errorf("len(paths) = %d, want strictly %d modern Go routes", len(paths), len(expectedModernMethods))
	}

	httpMethodKeys := map[string]bool{
		"get": true, "put": true, "post": true, "delete": true,
		"options": true, "head": true, "patch": true, "trace": true,
	}

	seenOpIDs := make(map[string]string)
	for p, methods := range expectedModernMethods {
		rawItem, exists := paths[p]
		if !exists {
			t.Errorf("missing registered modern path %q in openapi.yaml", p)
			continue
		}
		item, ok := rawItem.(map[string]any)
		if !ok {
			t.Errorf("path %q must be a mapping", p)
			continue
		}
		wantMethodSet := make(map[string]bool, len(methods))
		for _, m := range methods {
			wantMethodSet[m] = true
			rawOp, hasMethod := item[m]
			if !hasMethod {
				t.Errorf("path %q missing HTTP method %q", p, m)
				continue
			}
			op, ok := rawOp.(map[string]any)
			if !ok {
				t.Errorf("path %q method %q must be a mapping", p, m)
				continue
			}
			opID, _ := op["operationId"].(string)
			if opID == "" {
				t.Errorf("%s %s missing operationId", strings.ToUpper(m), p)
			} else if prev, dup := seenOpIDs[opID]; dup {
				t.Errorf("duplicate operationId %q on %s %s (previously %s)", opID, strings.ToUpper(m), p, prev)
			} else {
				seenOpIDs[opID] = strings.ToUpper(m) + " " + p
			}
			if dep, _ := op["deprecated"].(bool); dep {
				t.Errorf("modern operation %s %s must not set deprecated: true", strings.ToUpper(m), p)
			}
		}
		for k := range item {
			if httpMethodKeys[k] && !wantMethodSet[k] {
				t.Errorf("path %q documents unexpected HTTP method %q", p, k)
			}
		}
	}

	// Verify no extra paths, .php/.py paths, or root /proxy exist in openapi.yaml.
	for p := range paths {
		if strings.Contains(strings.ToLower(p), ".php") || strings.Contains(strings.ToLower(p), ".py") || p == "/proxy" {
			t.Errorf("openapi.yaml must not contain legacy path %q", p)
		}
		if _, isMod := expectedModernMethods[p]; !isMod {
			t.Errorf("openapi.yaml documents unregistered path %q", p)
		}
	}

	// 2b. Transitive reachability check: every component must be referenced from paths or security (0 unused orphans).
	components, _ := doc["components"].(map[string]any)
	reachable := make(map[string]bool)
	var queue []string
	enqueueRef := func(ref string) {
		if !strings.HasPrefix(ref, "#/components/") || reachable[ref] {
			return
		}
		reachable[ref] = true
		queue = append(queue, ref)
	}
	var collectRefs func(node any)
	collectRefs = func(node any) {
		switch v := node.(type) {
		case map[string]any:
			if refStr, ok := v["$ref"].(string); ok {
				enqueueRef(refStr)
			}
			for _, child := range v {
				collectRefs(child)
			}
		case []any:
			for _, child := range v {
				collectRefs(child)
			}
		}
	}
	collectRefs(paths)
	for len(queue) > 0 {
		ptr := queue[0]
		queue = queue[1:]
		if target, ok := resolveJSONPointerValue(doc, ptr); ok {
			collectRefs(target)
		}
	}
	usedSecuritySchemes := make(map[string]bool)
	collectSec := func(secNode any) {
		secList, _ := secNode.([]any)
		for _, item := range secList {
			secMap, _ := item.(map[string]any)
			for k := range secMap {
				usedSecuritySchemes[k] = true
			}
		}
	}
	collectSec(doc["security"])
	for _, rawItem := range paths {
		item, _ := rawItem.(map[string]any)
		for k, rawOp := range item {
			if httpMethodKeys[k] {
				if op, ok := rawOp.(map[string]any); ok {
					collectSec(op["security"])
				}
			}
		}
	}
	for _, section := range []string{"schemas", "responses", "parameters", "requestBodies", "headers"} {
		secMap, _ := components[section].(map[string]any)
		for name := range secMap {
			ptr := "#/components/" + section + "/" + name
			if !reachable[ptr] {
				t.Errorf("unused orphan component %s", ptr)
			}
		}
	}
	if secSchemesMap, ok := components["securitySchemes"].(map[string]any); ok {
		for name := range secSchemesMap {
			if !usedSecuritySchemes[name] {
				t.Errorf("unused orphan securityScheme %q", name)
			}
		}
	}

	// 3. Verify all 13 canonical platforms from NewDefaultRegistry match ParsePlatformPath enum 1:1.
	params, _ := components["parameters"].(map[string]any)
	platParam, _ := params["ParsePlatformPath"].(map[string]any)
	platSchema, _ := platParam["schema"].(map[string]any)
	enumVals, _ := platSchema["enum"].([]any)

	var specPlatforms []string
	for _, ev := range enumVals {
		if s, ok := ev.(string); ok {
			specPlatforms = append(specPlatforms, s)
		}
	}
	sort.Strings(specPlatforms)

	var regPlatforms []string
	for _, info := range NewDefaultRegistry(nil).List() {
		regPlatforms = append(regPlatforms, info.Name)
	}
	sort.Strings(regPlatforms)

	if strings.Join(specPlatforms, ",") != strings.Join(regPlatforms, ",") {
		t.Errorf("ParsePlatformPath enum mismatch:\n  spec: %v\n  reg:  %v", specPlatforms, regPlatforms)
	}

	// 4. Verify all required component schemas and securitySchemes exist.
	secSchemes, _ := components["securitySchemes"].(map[string]any)
	for _, ss := range []string{"ApiKeyHeader", "BearerAuth", "ApiKeyQuery"} {
		if _, exists := secSchemes[ss]; !exists {
			t.Errorf("missing securityScheme %q", ss)
		}
	}

	schemas, _ := components["schemas"].(map[string]any)
	requiredSchemas := []string{
		"ErrorResponse", "MediaData", "Author", "LivePhotoItem", "VideoBackupItem",
		"Statistics", "Music", "UnifiedMediaItem", "ImageCandidate", "StreamCandidate",
		"CommentMediaMeta", "CommentItem", "CommentStatus", "CopywritingInfo",
		"DouyinHomeData", "BatchParseRequest", "BatchParseItem", "BatchParseResponse",
		"QRCodeCreateResult", "QRCodeStatusResult", "AuthSessionInfo", "AuthUserSummary",
		"PlatformInfo", "HealthData", "ServiceInfo",
	}
	for _, name := range requiredSchemas {
		if _, exists := schemas[name]; !exists {
			t.Errorf("missing required component schema %q", name)
		}
	}

	// 5. Verify strict oneOf mutual exclusivity, PlatformInfo cleanliness & unified parse response contract.
	for _, strictEnvelope := range []string{"MediaParseResponse", "DouyinHomeResponse", "DoubaoDuihuaResponse", "ErrorResponse"} {
		if envSchema, ok := schemas[strictEnvelope].(map[string]any); !ok || envSchema["additionalProperties"] != false {
			t.Errorf("%s must set additionalProperties: false so ParseUnifiedResponse oneOf branches are strictly disjoint", strictEnvelope)
		}
	}
	if bpi, ok := schemas["BatchParseItem"].(map[string]any); ok {
		props, _ := bpi["properties"].(map[string]any)
		dataProp, _ := props["data"].(map[string]any)
		if _, hasAnyOf := dataProp["anyOf"]; !hasAnyOf {
			t.Errorf("BatchParseItem.properties.data must use anyOf to avoid overlapping array [] match under oneOf")
		}
		if _, hasOneOf := dataProp["oneOf"]; hasOneOf {
			t.Errorf("BatchParseItem.properties.data must not use overlapping oneOf")
		}
	}
	if pi, ok := schemas["PlatformInfo"].(map[string]any); ok {
		props, _ := pi["properties"].(map[string]any)
		if _, hasLegacy := props["legacy_paths"]; hasLegacy {
			t.Errorf("PlatformInfo schema must not declare removed legacy_paths field")
		}
	}
	for _, parsePath := range []string{"/api/v1/parse", "/api/v1/parse/{platform}"} {
		pItem, _ := paths[parsePath].(map[string]any)
		for _, m := range []string{"get", "post"} {
			op, _ := pItem[m].(map[string]any)
			resps, _ := op["responses"].(map[string]any)
			r200, _ := resps["200"].(map[string]any)
			if ref, _ := r200["$ref"].(string); ref != "#/components/responses/ParseUnifiedResponse" {
				t.Errorf("%s %s 200 response $ref = %q, want #/components/responses/ParseUnifiedResponse", strings.ToUpper(m), parsePath, ref)
			}
		}
	}
}

func resolveJSONPointer(root map[string]any, ptr string) bool {
	_, ok := resolveJSONPointerValue(root, ptr)
	return ok
}

func resolveJSONPointerValue(root map[string]any, ptr string) (any, bool) {
	if !strings.HasPrefix(ptr, "#/") {
		return nil, false
	}
	parts := strings.Split(ptr[2:], "/")
	var cur any = root
	for _, rawPart := range parts {
		part := strings.ReplaceAll(strings.ReplaceAll(rawPart, "~1", "/"), "~0", "~")
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := m[part]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

// --- Zero-Dependency Strict YAML 1.2 Parser for OpenAPI Spec Verification ---

type yamlLine struct {
	num     int
	indent  int
	content string
	raw     string
}

type strictYAMLParser struct {
	lines []yamlLine
	pos   int
}

func parseStrictYAML(src string) (any, error) {
	rawLines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	lines := make([]yamlLine, 0, len(rawLines))
	for i, raw := range rawLines {
		indent := 0
		for indent < len(raw) && raw[indent] == ' ' {
			indent++
		}
		if indent < len(raw) && raw[indent] == '\t' {
			return nil, fmt.Errorf("line %d: tab indentation is forbidden in YAML", i+1)
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			lines = append(lines, yamlLine{num: i + 1, indent: indent, content: "", raw: raw})
			continue
		}
		lines = append(lines, yamlLine{num: i + 1, indent: indent, content: raw[indent:], raw: raw})
	}
	p := &strictYAMLParser{lines: lines}
	p.skipBlank()
	if p.pos >= len(p.lines) {
		return nil, fmt.Errorf("empty YAML document")
	}
	val, err := p.parseBlock(p.lines[p.pos].indent)
	if err != nil {
		return nil, err
	}
	p.skipBlank()
	if p.pos < len(p.lines) {
		return nil, fmt.Errorf("line %d: unexpected trailing YAML content %q", p.lines[p.pos].num, p.lines[p.pos].content)
	}
	return val, nil
}

func (p *strictYAMLParser) skipBlank() {
	for p.pos < len(p.lines) && p.lines[p.pos].content == "" {
		p.pos++
	}
}

func (p *strictYAMLParser) parseBlock(indent int) (any, error) {
	p.skipBlank()
	if p.pos >= len(p.lines) {
		return nil, nil
	}
	if p.lines[p.pos].indent != indent {
		return nil, fmt.Errorf("line %d: expected indent %d, got %d (%q)", p.lines[p.pos].num, indent, p.lines[p.pos].indent, p.lines[p.pos].content)
	}
	if isYAMLSeqItem(p.lines[p.pos].content) {
		return p.parseSeq(indent)
	}
	return p.parseMap(indent)
}

func isYAMLSeqItem(s string) bool {
	return s == "-" || strings.HasPrefix(s, "- ")
}

func (p *strictYAMLParser) parseSeq(indent int) ([]any, error) {
	var out []any
	for {
		p.skipBlank()
		if p.pos >= len(p.lines) {
			break
		}
		ln := p.lines[p.pos]
		if ln.indent < indent {
			break
		}
		if ln.indent > indent {
			return nil, fmt.Errorf("line %d: unexpected indentation %d inside sequence at %d", ln.num, ln.indent, indent)
		}
		if !isYAMLSeqItem(ln.content) {
			break
		}
		rest := strings.TrimSpace(strings.TrimPrefix(ln.content, "-"))
		itemIndent := indent + 2
		p.pos++

		if rest == "" {
			p.skipBlank()
			if p.pos < len(p.lines) && p.lines[p.pos].indent > indent {
				val, err := p.parseBlock(p.lines[p.pos].indent)
				if err != nil {
					return nil, err
				}
				out = append(out, val)
			} else {
				out = append(out, nil)
			}
			continue
		}

		if key, valPart, isMapEntry := splitYAMLMappingLine(rest); isMapEntry {
			m := make(map[string]any)
			if err := p.parseMapEntryInto(m, ln.num, itemIndent, key, valPart); err != nil {
				return nil, err
			}
			if err := p.parseMapRemainder(m, itemIndent); err != nil {
				return nil, err
			}
			out = append(out, m)
			continue
		}

		if rest == "|" || rest == "|-" || rest == "|+" || rest == ">" || rest == ">-" || rest == ">+" {
			txt := p.parseBlockScalar(indent)
			out = append(out, txt)
			continue
		}

		scalar, err := parseYAMLScalar(stripYAMLComment(rest))
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", ln.num, err)
		}
		out = append(out, scalar)
	}
	return out, nil
}

func (p *strictYAMLParser) parseMap(indent int) (map[string]any, error) {
	m := make(map[string]any)
	if err := p.parseMapRemainder(m, indent); err != nil {
		return nil, err
	}
	return m, nil
}

func (p *strictYAMLParser) parseMapRemainder(m map[string]any, indent int) error {
	for {
		p.skipBlank()
		if p.pos >= len(p.lines) {
			break
		}
		ln := p.lines[p.pos]
		if ln.indent < indent {
			break
		}
		if ln.indent > indent {
			return fmt.Errorf("line %d: unexpected indentation %d inside mapping at %d (%q)", ln.num, ln.indent, indent, ln.content)
		}
		if isYAMLSeqItem(ln.content) {
			return fmt.Errorf("line %d: unexpected sequence item inside mapping at indent %d", ln.num, indent)
		}
		key, valPart, ok := splitYAMLMappingLine(ln.content)
		if !ok {
			return fmt.Errorf("line %d: invalid mapping entry %q", ln.num, ln.content)
		}
		p.pos++
		if err := p.parseMapEntryInto(m, ln.num, indent, key, valPart); err != nil {
			return err
		}
	}
	return nil
}

func (p *strictYAMLParser) parseMapEntryInto(m map[string]any, lineNum, mapIndent int, rawKey, valPart string) error {
	keyVal, err := parseYAMLScalar(rawKey)
	if err != nil {
		return fmt.Errorf("line %d: invalid mapping key %q: %w", lineNum, rawKey, err)
	}
	key := fmt.Sprint(keyVal)
	if _, dup := m[key]; dup {
		return fmt.Errorf("line %d: duplicate mapping key %q", lineNum, key)
	}

	valTrim := strings.TrimSpace(stripYAMLComment(valPart))
	if valTrim == "|" || valTrim == "|-" || valTrim == "|+" || valTrim == ">" || valTrim == ">-" || valTrim == ">+" {
		m[key] = p.parseBlockScalar(mapIndent)
		return nil
	}
	if valTrim == "" {
		p.skipBlank()
		if p.pos < len(p.lines) && p.lines[p.pos].indent > mapIndent {
			child, err := p.parseBlock(p.lines[p.pos].indent)
			if err != nil {
				return err
			}
			m[key] = child
			return nil
		}
		// Sequence indented at the same level as its parent mapping key is legal YAML.
		if p.pos < len(p.lines) && p.lines[p.pos].indent == mapIndent && isYAMLSeqItem(p.lines[p.pos].content) {
			child, err := p.parseSeq(mapIndent)
			if err != nil {
				return err
			}
			m[key] = child
			return nil
		}
		m[key] = nil
		return nil
	}

	scalar, err := parseYAMLScalar(valTrim)
	if err != nil {
		return fmt.Errorf("line %d: %w", lineNum, err)
	}
	m[key] = scalar
	return nil
}

func (p *strictYAMLParser) parseBlockScalar(parentIndent int) string {
	var collected []string
	blockIndent := -1
	for p.pos < len(p.lines) {
		ln := p.lines[p.pos]
		if strings.TrimSpace(ln.raw) == "" {
			collected = append(collected, "")
			p.pos++
			continue
		}
		if ln.indent <= parentIndent {
			break
		}
		if blockIndent < 0 {
			blockIndent = ln.indent
		}
		if ln.indent < blockIndent {
			break
		}
		collected = append(collected, ln.raw[blockIndent:])
		p.pos++
	}
	return strings.TrimRight(strings.Join(collected, "\n"), "\n")
}

func splitYAMLMappingLine(line string) (key string, val string, ok bool) {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				if i+1 < len(line) && line[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case ':':
			if i+1 == len(line) || line[i+1] == ' ' || line[i+1] == '\t' {
				k := strings.TrimSpace(line[:i])
				if k == "" {
					return "", "", false
				}
				v := ""
				if i+1 < len(line) {
					v = strings.TrimSpace(line[i+1:])
				}
				return k, v, true
			}
		}
	}
	return "", "", false
}

func stripYAMLComment(s string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		if ch == '"' {
			inDouble = true
		} else if ch == '\'' {
			inSingle = true
		} else if ch == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return strings.TrimSpace(s[:i])
		}
	}
	return strings.TrimSpace(s)
}

func parseYAMLScalar(s string) (any, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "null" || s == "~" {
		return nil, nil
	}
	if s == "{}" {
		return map[string]any{}, nil
	}
	if s == "[]" {
		return []any{}, nil
	}
	if strings.HasPrefix(s, "\"") {
		if len(s) < 2 || !strings.HasSuffix(s, "\"") {
			return nil, fmt.Errorf("unterminated double-quoted string %q", s)
		}
		var out string
		if err := json.Unmarshal([]byte(s), &out); err != nil {
			return nil, fmt.Errorf("invalid double-quoted string %q: %w", s, err)
		}
		return out, nil
	}
	if strings.HasPrefix(s, "'") {
		if len(s) < 2 || !strings.HasSuffix(s, "'") {
			return nil, fmt.Errorf("unterminated single-quoted string %q", s)
		}
		inner := s[1 : len(s)-1]
		return strings.ReplaceAll(inner, "''", "'"), nil
	}
	if s == "true" {
		return true, nil
	}
	if s == "false" {
		return false, nil
	}
	if iv, err := strconv.ParseInt(s, 10, 64); err == nil {
		return iv, nil
	}
	if fv, err := strconv.ParseFloat(s, 64); err == nil {
		return fv, nil
	}
	return s, nil
}
