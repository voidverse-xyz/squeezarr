package httpapi

import "testing"

func TestPolicyRejectsAmbiguousJSON(t *testing.T) {
	for _, input := range []string{
		`{"requireSdrH264":null}`, `{"rules":null}`, `{"rules":{"languages":[null]}}`,
		`{"rules":{"hasSubtitles":true,"HasSubtitles":false}}`,
		`{"profiles":[{"enabled":false,"en\u0061bled":true}]}`, `{}{}`, `null`, `[]`,
	} {
		if validObject([]byte(input)) {
			t.Errorf("accepted ambiguous JSON %s", input)
		}
	}
	if !validObject([]byte(`{"a":[],"b":[{"enabled":false},{"enabled":true}]}`)) {
		t.Fatal("rejected valid nested payload")
	}
}
