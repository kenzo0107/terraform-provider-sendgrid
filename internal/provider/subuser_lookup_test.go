// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/kenzo0107/sendgrid"
)

type fakeSubusersAPI struct {
	mu       sync.Mutex
	subusers []*sendgrid.Subuser
	nextID   int64
	maxLimit int
}

func newFakeSubusersAPI(usernames ...string) *fakeSubusersAPI {
	f := &fakeSubusersAPI{nextID: 1}
	for _, u := range usernames {
		f.add(u)
	}
	return f
}

func (f *fakeSubusersAPI) add(username string) *sendgrid.Subuser {
	s := &sendgrid.Subuser{ID: f.nextID, Username: username, Email: username + "@example.com", Region: "global"}
	f.nextID++
	f.subusers = append(f.subusers, s)
	return s
}

func (f *fakeSubusersAPI) remove(username string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeLocked(username)
}

func (f *fakeSubusersAPI) removeLocked(username string) {
	for i, s := range f.subusers {
		if s.Username == username {
			f.subusers = append(f.subusers[:i], f.subusers[i+1:]...)
			return
		}
	}
}

func (f *fakeSubusersAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/subusers":
		f.list(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/subusers":
		var in sendgrid.InputCreateSubuser
		if !decodeFakeRequest(w, r, &in) {
			return
		}
		s := f.add(in.Username)
		_ = json.NewEncoder(w).Encode(sendgrid.OutputCreateSubuser{UserID: s.ID, Username: s.Username, Email: s.Email, Region: s.Region})
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/subusers/"):
		f.removeLocked(strings.TrimPrefix(r.URL.Path, "/subusers/"))
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeSubusersAPI) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, offset := 100, 0
	if v := q.Get("limit"); v != "" {
		limit, _ = strconv.Atoi(v)
	}
	if v := q.Get("offset"); v != "" {
		offset, _ = strconv.Atoi(v)
	}

	matched := []*sendgrid.Subuser{}
	for _, s := range f.subusers {
		if strings.Contains(s.Username, q.Get("username")) {
			matched = append(matched, s)
		}
	}
	if f.maxLimit > 0 {
		limit = min(limit, f.maxLimit)
	}
	if offset > len(matched) {
		offset = len(matched)
	}
	end := min(offset+limit, len(matched))
	_ = json.NewEncoder(w).Encode(matched[offset:end])
}

func fakeSubusersClient(t *testing.T, api http.Handler) *sendgrid.Client {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	return sendgrid.New("dummy", sendgrid.OptionBaseURL(srv.URL))
}

func fakeSubusersProviderFactories(client *sendgrid.Client) map[string]func() (tfprotov6.ProviderServer, error) {
	return map[string]func() (tfprotov6.ProviderServer, error){
		"sendgrid": providerserver.NewProtocol6WithError(&fakeAPIProvider{sendgridProvider: sendgridProvider{version: "test"}, client: client}),
	}
}

func TestFindSubuserByUsername(t *testing.T) {
	pageOfLongerUsernames := make([]string, 0, subuserListPageSize+1)
	pageOfLongerUsernames = append(pageOfLongerUsernames, "example-test")
	for i := range subuserListPageSize {
		pageOfLongerUsernames = append(pageOfLongerUsernames, fmt.Sprintf("example-%03d", i))
	}

	cases := []struct {
		name      string
		usernames []string
		lookup    string
		maxLimit  int
		wantFound bool
	}{
		{name: "returns the exact match when a longer username is listed first", usernames: []string{"example-test", "example"}, lookup: "example", wantFound: true},
		{name: "returns the exact match beyond the first page", usernames: append(pageOfLongerUsernames, "example"), lookup: "example", wantFound: true},
		{name: "returns the exact match when the API caps the page size below the requested limit", usernames: []string{"example-test", "example-dev", "example"}, lookup: "example", maxLimit: 2, wantFound: true},
		{name: "returns nil when only usernames containing the requested one exist", usernames: []string{"example-test"}, lookup: "example", wantFound: false},
		{name: "returns nil when nothing matches", usernames: nil, lookup: "example", wantFound: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeSubusersAPI(tc.usernames...)
			api.maxLimit = tc.maxLimit
			client := fakeSubusersClient(t, api)

			got, err := findSubuserByUsername(context.Background(), client, tc.lookup)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.wantFound {
				if got != nil {
					t.Fatalf("got subuser %q, want nil", got.Username)
				}
				return
			}
			if got == nil || got.Username != tc.lookup {
				t.Fatalf("got %+v, want username %q", got, tc.lookup)
			}
		})
	}
}

func TestSubuserResource_IgnoresSubusersWhoseUsernameContainsTheRequestedOne(t *testing.T) {
	api := newFakeSubusersAPI("example-test", "example")
	resourceName := "sendgrid_subuser.example"
	config := `
resource "sendgrid_subuser" "example" {
  username = "example"
  email    = "example@example.com"
  password = "dummy-password"
}
`

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: fakeSubusersProviderFactories(fakeSubusersClient(t, api)),
		Steps: []resource.TestStep{
			{
				Config: `
import {
  to = sendgrid_subuser.example
  id = "example"
}
` + config,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(resourceName, "id", "2"),
					resource.TestCheckResourceAttr(resourceName, "email", "example@example.com"),
				),
			},
			{
				PreConfig: func() { api.remove("example") },
				Config:    config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(resourceName, plancheck.ResourceActionCreate)},
				},
			},
		},
	})
}
