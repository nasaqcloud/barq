package rules

import (
	"strings"
	"testing"
)

func TestIsolationSettings(t *testing.T) {
	def := Default()
	if def.Engine.ServeOriginSecretScope != SecretShared || def.Engine.ServeSocketMode != "0660" {
		t.Fatalf("defaults changed: %+v", def.Engine)
	}
	for yaml, ok := range map[string]bool{
		`engine: {serve_origin_secret_scope: site}`:                             true,
		`engine: {serve_origin_secret_scope: per_host}`:                         false,
		`engine: {serve_listen: "unix:/run/barq-front/serve.sock"}`:             true,
		`engine: {serve_listen: "unix:serve.sock"}`:                             false,
		`engine: {serve_listen: "unix:/run/x.sock", serve_socket_mode: "0666"}`: false,
		`engine: {serve_listen: "unix:/run/x.sock", serve_socket_mode: "0661"}`: false,
		`engine: {serve_listen: "unix:/run/x.sock", serve_socket_mode: "rw"}`:   false,
		`engine: {serve_listen: "127.0.0.1:7080"}`:                              true,
		`key: {ignore_vary: [X-Currency]}`:                                      true,
		`key: {ignore_vary: [Cookie]}`:                                          false,
		`key: {ignore_vary: ["*"]}`:                                             false,
	} {
		if _, err := Parse([]byte(yaml)); (err == nil) != ok {
			t.Errorf("%s: err = %v, want ok = %v", yaml, err, ok)
		}
	}
	b := Default()
	b.Engine.ServeOriginSecretScope, b.Engine.ServeSocketMode = SecretPerSite, "0600"
	got := strings.Join(RestartFields(def, b), ",")
	if !strings.Contains(got, "serve_origin_secret_scope") || !strings.Contains(got, "serve_socket_mode") {
		t.Errorf("restart fields = %q", got)
	}
}
