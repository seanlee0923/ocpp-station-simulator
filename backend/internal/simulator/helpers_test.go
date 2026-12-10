package simulator

import (
	"encoding/json"
	"testing"
)

func TestDataValueSendsJSONAsIsAndTextAsString(t *testing.T) {
	for input, want := range map[string]string{
		`{"a":1}`: `{"a":1}`,
		`[1,2]`:   `[1,2]`,
		`hello`:   `"hello"`,
		`{broken`: `"{broken"`,
	} {
		got, err := json.Marshal(dataValue(input))
		if err != nil || string(got) != want {
			t.Errorf("dataValue(%q) = %s, %v; want %s", input, got, err, want)
		}
	}
}
