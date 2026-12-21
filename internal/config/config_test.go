package config

import "testing"

func TestUIPort(t *testing.T) {
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{nil, "80"},
		{map[string]string{"BACKUP_UI_PORT": "8080"}, "8080"},
		{map[string]string{"BACKUP_API_PORT": "9000"}, "9000"},
		{map[string]string{"BACKUP_UI_PORT": "81", "BACKUP_API_PORT": "9000"}, "81"},
	} {
		got := Load(func(k string) string { return tc.env[k] }).UIPort
		if got != tc.want {
			t.Errorf("UIPort with %v = %q, want %q", tc.env, got, tc.want)
		}
	}
}
