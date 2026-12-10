package devin

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The host reads the rendered body of an SDK extension's 400 with these
// expressions (Magpie abcb1c18: internal/gateway/fallback.go,
// internal/provider/plugins.go, internal/gateway/routing.go and
// internal/gateway/gateway.go). shapeRefused needs shapeWords and none of
// the four exclusions; a named field or an overflow is read first.
var (
	hostShapeWords    = regexp.MustCompile(`(?i)failed to deserialize|unknown (item |content |input )?(type|variant|field|parameter)|does not match any of the expected tags|unknown_parameter|unrecognized (request argument|field|parameter)|extra (inputs|fields) are not permitted|additional properties are not allowed|schema exceeds the maximum (nesting )?depth|schema[^"]{0,60}\bnesting depth\b|function_declarations\[\d+\]\.parameters\b|schema specified other fields alongside any_?of|InferHub\.001001005\.400`)
	hostQuotaWords    = regexp.MustCompile(`(?i)quota|insufficient|balance|credit|billing|out of budget|budget (exceeded|exhausted)|exceeded|rate.?limit|usage.?limit|limit.?reached|(?:hit|reached) your .*limit|limit.{0,24}resets|too many requests|overloaded|余额|额度|欠费|限流|频率|频繁|速率|套餐|用量|上限`)
	hostCreditWords   = regexp.MustCompile(`(?i)insufficient.?(balance|credit|fund)|balance|credit|billing|payment|arrear|overdue|suspended|余额|欠费|充值|账户.*(不足|停)`)
	hostUnservedWords = regexp.MustCompile(`(?i)model.{0,80}(not (supported|accessible|available|found|enabled|allowed)|unsupported|does ?n[o']t exist|may not exist or you may not have access|unknown|invalid)|not_found_error.{0,40}"model: |(no such|unknown|invalid|unsupported) model|model_not_found|invalid_model|has no provider supported|deployment[ _]?not[ _]?found|deployment.{0,60}does ?n[o']t exist|模型.{0,12}(不存在|不支持|无权|未开通|不认识|无法识别)|(不认识|无法识别).{0,12}模型`)
	hostRefusedWords  = regexp.MustCompile(`(?i)unapproved channel|illegal api invocation|system prompt carries another agent's identity line`)
	hostNamedField    = regexp.MustCompile("(?i)\\b(?:unknown (?:name|field|parameter)|unsupported (?:parameter|field|property|argument)|unrecognized (?:request )?(?:argument|parameter)(?: supplied)?):?\\s*['\"\x60]([a-z_]+)['\"\x60]")
	hostTooLong       = regexp.MustCompile(`(?i)context_length_exceeded|prompt is too long|input is too long|(exceeds?|exceeded|over|beyond)( the)?( model'?s?)?( maximum)? context|context (length|limit|window) (exceeded|is exceeded)|context (window )?(is )?full\b|maximum context length|too many (input |prompt )?tokens|上下文(长度)?(超|过长)|超(过|出)(了)?(模型)?(的)?(最大)?上下文` +
		`|input token count.*exceeds the maximum|maximum prompt length is \d|reduce the length of the messages|maximum allowed input length|longer than the model'?s? context length|available context size|greater than the context length|prompt token count of [\d,]+ exceeds the limit|context window exceeds limit|exceeded model token limit|configured context size|prompt too long|prompt exceeds max length|context_window_exceeded|exceeded (max |maximum )?context length|range of input length should be|token limit exceeded|input tokens? (count )?(exceeds?|exceeded) (the )?(max(imum)? )?limit` +
		`|(内容|输入|文本|提示词?|prompt|问题|对话|消息)(内容|文本)?(长度)?\s*(太长|过长|超长)|字数(太多|过多)` +
		`|(内容|输入|文本|提示词?|prompt|问题|对话|消息)[^，。,.;；!！]{0,12}超(过|出)[^，。,.;；!！]{0,12}(长度|token|令牌|字数)` +
		`|(输入|提示词?|prompt)\s*的?\s*(长度|token|令牌|字数)[^，。,.;；!！]{0,8}超(过|出)`)
)

// hostExcluded is every other way the host reads a 400 body first.
func hostExcluded(text string) bool {
	return hostQuotaWords.MatchString(text) || hostCreditWords.MatchString(text) || hostUnservedWords.MatchString(text) ||
		hostRefusedWords.MatchString(text) || hostTooLong.MatchString(text) || hostNamedField.MatchString(text)
}

// hostKeepsShapeRefusal is the host's shapeRefused for a 400 body.
func hostKeepsShapeRefusal(message string) bool {
	return hostShapeWords.MatchString(message) && !hostExcluded(message)
}

// hostWithholdsReason says why a codec reason stays out of the closed set:
// the word "model" anywhere (ModelUnserved reads it within 80 characters
// before "unknown", "unsupported" or "invalid") or any exclusion.
func hostWithholdsReason(reason string) bool {
	return strings.Contains(strings.ToLower(reason), "model") || hostExcluded(reason)
}

func TestRequestReasonsStayShapeRefusalsForTheHost(t *testing.T) {
	if len(requestReasons) == 0 {
		t.Fatal("the codec published no static reason")
	}
	for reason := range requestReasons {
		message := RequestFailureMessage(errors.New(reason))
		if message != RequestShapeMessage+" ("+reason+")" || !hostKeepsShapeRefusal(message) {
			t.Fatalf("published reason is not a host shape refusal: %q", message)
		}
	}
	fallback := RequestFailureMessage(errors.New("anything"))
	if fallback != RequestShapeMessage+" ("+UnrecognizedRequestReason+")" || !hostKeepsShapeRefusal(fallback) {
		t.Fatalf("unrecognized reason is not a host shape refusal: %q", fallback)
	}
	// Each control must trip the expression it stands for.
	for name, control := range map[string]struct {
		message string
		trips   *regexp.Regexp
	}{
		"unserved reason": {RequestShapeMessage + " (explicit model name or UID required; enum-only models are unsupported)", hostUnservedWords},
		"model before unknown": {strings.Replace(RequestShapeMessage, "this request:", "this request to its native model:", 1) +
			" (" + UnrecognizedRequestReason + ")", hostUnservedWords},
		"quota":           {RequestShapeMessage + " (rate limit reached)", hostQuotaWords},
		"credit":          {RequestShapeMessage + " (insufficient credit)", hostCreditWords},
		"refused channel": {RequestShapeMessage + " (illegal api invocation)", hostRefusedWords},
		"overflow":        {RequestShapeMessage + " (prompt is too long)", hostTooLong},
		"named field":     {RequestShapeMessage + " (unknown field: 'tools')", hostNamedField},
	} {
		if !control.trips.MatchString(control.message) || hostKeepsShapeRefusal(control.message) {
			t.Fatalf("%s control passed as a shape refusal: %q", name, control.message)
		}
	}
}

type requestTextError struct{ text string }

func (err *requestTextError) Error() string { return err.text }

func TestRequestFailureMessageNeverReflectsErrorText(t *testing.T) {
	const marker = "selected-fixture-secret"
	fallback := RequestShapeMessage + " (" + UnrecognizedRequestReason + ")"
	for name, err := range map[string]error{
		"absent":                  nil,
		"credential":              errors.New(marker),
		"credential in header":    errors.New("authorization: bearer " + marker),
		"request text":            fmt.Errorf("unsupported tool schema %q for %s", `{"type":"object"}`, "caller content"),
		"wrapped static reason":   fmt.Errorf("%s: %w", "Messages server tools are unsupported", errors.New(marker)),
		"static reason plus text": errors.New("Messages server tools are unsupported " + marker),
		"typed error with text":   &requestTextError{text: marker},
		"withheld model reason":   errors.New("explicit model name or UID required; enum-only models are unsupported"),
		"overlong":                errors.New(strings.Repeat("a", 121)),
		"non printable":           errors.New("refused\n" + marker),
	} {
		if reason, ok := RequestReason(err); ok || reason != "" {
			t.Fatalf("%s: unpublished text became reason %q", name, reason)
		}
		if message := RequestFailureMessage(err); message != fallback || strings.Contains(message, marker) ||
			strings.Contains(message, "caller content") || strings.Contains(message, "model") {
			t.Fatalf("%s: error text was reflected: %q", name, message)
		}
	}
}

// TestRequestReasonsEqualTheCodecStaticLiterals keeps the closed set equal
// to the codec's own string literals given to errors.New and fmt.Errorf
// without verbs, less the ones the host would read otherwise.
func TestRequestReasonsEqualTheCodecStaticLiterals(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	published := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			function, ok := selector.X.(*ast.Ident)
			if !ok || !(function.Name == "errors" && selector.Sel.Name == "New" ||
				function.Name == "fmt" && selector.Sel.Name == "Errorf") {
				return true
			}
			literal, ok := call.Args[0].(*ast.BasicLit)
			if !ok || literal.Kind != token.STRING {
				return true
			}
			text, err := strconv.Unquote(literal.Value)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(text, "%") {
				return true
			}
			published[text] = true
			return true
		})
	}
	if len(published) == 0 {
		t.Fatal("no codec static literal was found")
	}
	for text := range published {
		guarded := text != "" && len(text) <= 120 &&
			strings.IndexFunc(text, func(r rune) bool { return r < 0x20 || r > 0x7e }) < 0
		if want := guarded && !hostWithholdsReason(text); requestReasons[text] != want {
			t.Fatalf("codec literal %q is published = %v, want %v", text, requestReasons[text], want)
		}
	}
	for text := range requestReasons {
		if !published[text] {
			t.Fatalf("published reason %q is not a codec literal", text)
		}
	}
}
