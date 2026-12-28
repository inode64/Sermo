package config

import "testing"

func TestValidateWebsocketCheck(t *testing.T) {
	for _, u := range []string{"ws://h/s", "wss://h:8443/s", "http://h/s", "https://h/s"} {
		mustNotHave(t, validateService(t, "name: w\nservice: x\nchecks:\n  ws: { type: websocket, url: \""+u+"\" }\n"), "checks.ws")
	}

	mustHave(t, validateService(t, `
name: w
service: x
checks:
  ws: { type: websocket }
`), "url is required")

	mustHave(t, validateService(t, `
name: w
service: x
checks:
  ws: { type: websocket, url: "ftp://h/x" }
`), "scheme must be ws")
}

func TestValidateWebsocketTLSAndHeaders(t *testing.T) {
	assertServiceValidation(t, `
name: w
service: x
checks:
  ws: { type: websocket, url: "wss://h/s", tls: skip-verify, headers: { Host: app.example } }
`, "checks.ws", `
name: w
service: x
checks:
  typo: { type: websocket, url: "wss://h/s", tls: skipverify }
  list: { type: websocket, url: "wss://h/s", tls: [skip-verify], headers: ["Host: app.example"] }
`,
		`checks.typo.tls "skipverify" must be`,
		"checks.list.tls must be a boolean or a string",
		"checks.list.headers must be a mapping")
}
