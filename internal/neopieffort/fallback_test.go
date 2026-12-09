package neopieffort

import "testing"

// Rejections the fallback reads as being about the reasoning effort pick the
// nearest accepted value (or drop the effort when no value is accepted);
// rejections of another field, or of reasoning_content, change nothing.
func TestResolveFollowsNeoPiFallbackRules(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		params  string
		disable bool
		want    Fallback
		ok      bool
	}{
		{"azure xhigh to high", 400, `{"error":{"message":"Unsupported value: 'xhigh' is not supported with this model. Supported values are: 'low', 'medium', and 'high'.","param":"reasoning.effort","code":"unsupported_value"}}`,
			`{"reasoning":{"effort":"xhigh"}}`, false, Fallback{Value: "high"}, true},
		{"gateway levels for minimal", 400, `{"error":{"message":"level \"minimal\" not supported, valid levels: low, medium, high"}}`,
			`{"reasoning_effort":"minimal"}`, false, Fallback{Value: "low"}, true},
		{"none without a listed value is dropped", 400, `{"error":{"message":"reasoning_effort 'none' is not supported"}}`,
			`{"reasoning_effort":"none"}`, false, Fallback{Kind: Drop}, true},
		{"explicit disable takes none when offered", 400, `{"error":{"message":"Invalid reasoning effort. Supported values are: 'none', 'low', 'high'."}}`,
			`{"reasoning":{"effort":"high"}}`, true, Fallback{Value: "none"}, true},
		{"another field is not the effort", 400, `{"error":{"message":"Unsupported value: 'high'.","param":"temperature"}}`,
			`{"reasoning":{"effort":"high"}}`, false, Fallback{}, false},
		{"reasoning_content is not the effort", 400, `{"error":{"message":"reasoning_content must be passed back"}}`,
			`{"reasoning_effort":"high"}`, false, Fallback{}, false},
		{"only 400 and 422 qualify", 500, `{"error":{"message":"reasoning_effort 'xhigh' is not supported. Supported values are: 'high'."}}`,
			`{"reasoning_effort":"xhigh"}`, false, Fallback{}, false},
		{"strict kwargs whitelist strips the kwarg", 400, `{"error":{"message":"chat_template_kwargs.reasoning_effort is not supported"}}`,
			`{"chat_template_kwargs":{"reasoning_effort":"high"}}`, false, Fallback{Kind: StripTemplateKwarg}, true},
		{"string error envelope is read decoded", 400, `{"error":"Invalid reasoning.effort \"xhigh\"; try \"high\"."}`,
			`{"reasoning":{"effort":"xhigh"}}`, false, Fallback{Value: "high"}, true},
		{"flat message envelope", 400, `{"message":"reasoning_effort 'xhigh' invalid; allowed values: low, high"}`,
			`{"reasoning_effort":"xhigh"}`, false, Fallback{Value: "high"}, true},
		{"non-JSON body", 400, `not json: reasoning_effort "xhigh" is invalid, try "medium"`,
			`{"reasoning_effort":"xhigh"}`, false, Fallback{Value: "medium"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Resolve(tc.status, []byte(tc.body), []byte(tc.params), tc.disable)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("Resolve = %+v, %v; want %+v, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

// Apply rewrites every spelling of the effort in place and removes an
// emptied reasoning or kwargs object.
func TestApplyRewritesEverySpelling(t *testing.T) {
	for _, tc := range []struct {
		params, want string
		fallback     Fallback
	}{
		{`{"model":"m","reasoning":{"effort":"xhigh","summary":"auto"},"stream":true}`, `{"model":"m","reasoning":{"effort":"high","summary":"auto"},"stream":true}`, Fallback{Value: "high"}},
		{`{"model":"m","reasoning":{"effort":"none"},"stream":true}`, `{"model":"m","stream":true}`, Fallback{Kind: Drop}},
		{`{"reasoning_effort":"low","chat_template_kwargs":{"reasoning_effort":"low"}}`, `{}`, Fallback{Kind: Drop}},
		{`{"chat_template_kwargs":{"reasoning_effort":"high","enable_thinking":true}}`, `{"chat_template_kwargs":{"enable_thinking":true},"reasoning_effort":"high"}`, Fallback{Kind: StripTemplateKwarg}},
	} {
		got, changed := Apply([]byte(tc.params), tc.fallback)
		if !changed || string(got) != tc.want {
			t.Errorf("Apply(%s, %+v) = %s, %v; want %s", tc.params, tc.fallback, got, changed, tc.want)
		}
	}
}
