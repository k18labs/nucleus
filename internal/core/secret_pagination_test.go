package core

import (
	"encoding/json"
	"net/url"
	"testing"
)

func TestRESTSecretCursorContinuesAndBindsLimit(t *testing.T) {
	f := newRESTFixture(t)
	f.exec(`UPDATE roles SET permissions_json='["secret.manage"]' WHERE project_id='alpha' AND id='editor'`)
	login := f.request("POST", projectPath+"/auth/login", loginBody, nil)
	if login.Code != 200 {
		t.Fatalf("login = %d %s", login.Code, login.Body.String())
	}
	var credentials struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &credentials); err != nil {
		t.Fatal(err)
	}
	f.token = credentials.AccessToken
	if response := f.request("POST", projectPath+"/auth/step-up", `{"password":"a long test password"}`, nil); response.Code != 204 {
		t.Fatalf("step-up = %d %s", response.Code, response.Body.String())
	}
	for _, name := range []string{"api-a", "api-b"} {
		body, _ := json.Marshal(map[string]string{"name": name, "value": "value"})
		if response := f.request("POST", projectPath+"/secrets", string(body), nil); response.Code != 201 {
			t.Fatalf("create %s = %d %s", name, response.Code, response.Body.String())
		}
	}
	first := f.request("GET", projectPath+"/secrets?limit=1", "", nil)
	if first.Code != 200 {
		t.Fatalf("first page = %d %s", first.Code, first.Body.String())
	}
	var page struct {
		Items []struct {
			Name string `json:"name"`
		} `json:"items"`
		NextCursor *string `json:"next_cursor"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Name != "api-a" || page.NextCursor == nil {
		t.Fatalf("first page = %+v", page)
	}
	cursor := url.QueryEscape(*page.NextCursor)
	second := f.request("GET", projectPath+"/secrets?limit=1&cursor="+cursor, "", nil)
	if second.Code != 200 {
		t.Fatalf("second page = %d %s", second.Code, second.Body.String())
	}
	if err := json.Unmarshal(second.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Name != "api-b" || page.NextCursor != nil {
		t.Fatalf("second page = %+v", page)
	}
	changedLimit := f.request("GET", projectPath+"/secrets?limit=2&cursor="+cursor, "", nil)
	if changedLimit.Code != 400 {
		t.Fatalf("changed-limit cursor returned %d: %s", changedLimit.Code, changedLimit.Body.String())
	}
}
