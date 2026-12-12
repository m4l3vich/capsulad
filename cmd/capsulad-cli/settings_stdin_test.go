package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestBuildAppSettingChangesStdin(t *testing.T) {
	for _, tc := range []struct {
		name      string
		pair      string
		stdin     string
		wantKey   string
		wantJSON  string
		wantValue string
	}{
		{
			name:      "json-looking raw string",
			pair:      "marusia.session@-",
			stdin:     `{"token": "not-json"}` + "\n",
			wantKey:   "marusia.session",
			wantJSON:  `"{\"token\": \"not-json\"}"`,
			wantValue: `{"token": "not-json"}`,
		},
		{
			name:      "numeric-looking secret stays quoted",
			pair:      "vk.token@-",
			stdin:     "1234567890\n",
			wantKey:   "vk.token",
			wantJSON:  `"1234567890"`,
			wantValue: "1234567890",
		},
		{
			name:      "reads one line and strips CRLF",
			pair:      "vk.token=-",
			stdin:     "token-value\r\nignored-second-line\n",
			wantKey:   "vk.token",
			wantJSON:  `"token-value"`,
			wantValue: "token-value",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withStdin(t, tc.stdin)
			changes, err := buildAppSettingChanges([]string{tc.pair}, readSettingValue)
			if err != nil {
				t.Fatal(err)
			}
			if len(changes) != 1 || changes[0].Key != tc.wantKey || changes[0].ValueJson != tc.wantJSON {
				t.Fatalf("changes = %+v, want key=%q value=%s", changes, tc.wantKey, tc.wantJSON)
			}
			var decoded any
			if err := json.Unmarshal([]byte(changes[0].ValueJson), &decoded); err != nil {
				t.Fatal(err)
			}
			if s, ok := decoded.(string); !ok || s != tc.wantValue {
				t.Fatalf("decoded = %#v (%T), want string %q", decoded, decoded, tc.wantValue)
			}
		})
	}
}

func TestBuildAppSettingChangesRejectsInvalidStdinForms(t *testing.T) {
	withStdin(t, "")
	if _, err := buildAppSettingChanges([]string{"vk.token@-"}, readSettingValue); err == nil || !strings.Contains(err.Error(), "no value on stdin") {
		t.Fatalf("empty stdin = %v", err)
	}
	withStdin(t, "\n")
	if _, err := buildAppSettingChanges([]string{"vk.token@-"}, readSettingValue); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("empty line = %v", err)
	}
	for _, pairs := range [][]string{
		{"vk.token@-", "other=1"},
		{"other=1", "vk.token@-"},
		{"a@-", "b@-"},
	} {
		_, err := buildAppSettingChanges(pairs, func() (string, error) {
			t.Fatal("stdin was read despite a rejected mixture")
			return "", nil
		})
		if err == nil || !strings.Contains(err.Error(), "only setting") {
			t.Fatalf("%v = %v", pairs, err)
		}
	}
}

func TestBuildAppSettingChangesKeepsKeyValueSniffing(t *testing.T) {
	changes, err := buildAppSettingChanges([]string{"count=42", "name=hello"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if changes[0].ValueJson != "42" || changes[1].ValueJson != `"hello"` {
		t.Fatalf("changes = %+v", changes)
	}
}
