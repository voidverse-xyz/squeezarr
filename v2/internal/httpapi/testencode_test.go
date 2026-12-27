package httpapi

import "testing"

func TestTestEncodeCommand(t *testing.T) {
	c, _ := api(t, "")
	url := "files/fixture/test"
	body := map[string]any{"profileId": "test", "workerId": "local", "deviceId": ""}
	c.call("POST", url, body, 400)
	c.call("POST", url, body, 409, "If-Match", `"1"`)
	for _, bad := range []any{nil, "/dev/dri/renderD128", "../../source", 42} {
		body["deviceId"] = bad
		c.call("POST", url, body, 400, "If-Match", `"1"`)
	}
	body["deviceId"] = ""
	body["quality"] = map[string]string{"flags": "-vf crop"}
	c.call("POST", url, body, 400, "If-Match", `"1"`)
}
