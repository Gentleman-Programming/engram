package dashboard

import (
	"strings"
	"testing"

	"github.com/a-h/templ"
	"golang.org/x/net/html"
)

func TestManagedAccessPages(t *testing.T) {
	const message = "Try again <test>"
	const qr = "data:image/png;base64,AB+/AA=="
	type field struct {
		name, kind, autocomplete string
		required                 bool
	}
	username := field{"username", "text", "username", true}
	for _, tt := range []struct {
		name   string
		page   templ.Component
		action string
		fields []field
		text   []string
		image  string
	}{
		{
			name: "login", page: ManagedLoginPage(message), action: "/dashboard/login",
			fields: []field{username, {"password", "password", "current-password", true}, {"code", "text", "one-time-code", false}},
			text:   []string{"provisional password", "backup code", "authenticator"},
		},
		{
			name: "bootstrap", page: ManagedBootstrapPage(message), action: "/dashboard/bootstrap",
			fields: []field{{"token", "password", "off", true}, username},
			text:   []string{"first administrator"},
		},
		{
			name: "setup", page: ManagedSetupPage(message, "TEST<KEY>", qr), action: "/dashboard/setup",
			fields: []field{{"password", "password", "new-password", true}, {"code", "text", "one-time-code", true}},
			text:   []string{"TEST<KEY>"}, image: qr,
		},
		{
			name: "remote QR rejected", page: ManagedSetupPage(message, "TEST<KEY>", "https://example.invalid/qr"), action: "/dashboard/setup",
			fields: []field{{"password", "password", "new-password", true}, {"code", "text", "one-time-code", true}},
			text:   []string{"TEST<KEY>"},
		},
		{
			name: "backup", page: ManagedBackupCodesPage([]string{"FIRST<CODE>", "SECOND-CODE"}),
			text: []string{"FIRST<CODE>", "SECOND-CODE", "shown only once"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder
			if err := tt.page.Render(t.Context(), &out); err != nil {
				t.Fatal(err)
			}
			doc, err := html.Parse(strings.NewReader(out.String()))
			if err != nil {
				t.Fatal(err)
			}
			var visible strings.Builder
			var fields []field
			var forms, submits, alerts, images, links int
			for n := range doc.Descendants() {
				if n.Type == html.TextNode {
					if n.Parent.Data != "title" {
						visible.WriteString(n.Data)
					}
					continue
				}
				attrs := make(map[string]string)
				for _, a := range n.Attr {
					attrs[a.Key] = a.Val
				}
				if attrs["role"] == "alert" {
					alerts++
				}
				switch n.Data {
				case "script":
					t.Error("unexpected script")
				case "link":
					if !strings.HasPrefix(attrs["href"], "/dashboard/static/") {
						t.Error("unexpected external resource")
					}
				case "form":
					forms++
					if attrs["method"] != "post" || attrs["action"] != tt.action {
						t.Errorf("expected POST to %s", tt.action)
					}
				case "input":
					if n.Parent.Data != "label" || n.Parent.Parent.Data != "form" || attrs["value"] != "" {
						t.Errorf("expected empty, labelled form field %s", attrs["name"])
					}
					_, required := attrs["required"]
					fields = append(fields, field{attrs["name"], attrs["type"], attrs["autocomplete"], required})
				case "button":
					if attrs["type"] == "submit" && n.Parent.Data == "form" {
						submits++
					}
				case "img":
					images++
					if attrs["src"] != tt.image || attrs["alt"] == "" {
						t.Error("expected labelled, local PNG")
					}
				case "a":
					links++
					if attrs["href"] != "/dashboard/login" {
						t.Error("expected link back to login without credentials")
					}
				}
			}
			if len(fields) != len(tt.fields) {
				t.Fatalf("fields = %v, want %v", fields, tt.fields)
			}
			for i, want := range tt.fields {
				if fields[i] != want {
					t.Errorf("field = %v, want %v", fields[i], want)
				}
			}
			if tt.action != "" {
				if forms != 1 || submits != 1 || alerts != 1 || !strings.Contains(visible.String(), message) {
					t.Error("expected one submittable form and escaped error alert")
				}
			} else if forms != 0 || links != 1 || alerts != 0 {
				t.Error("expected only a login link after saving codes")
			}
			if (tt.image != "" && images != 1) || (tt.image == "" && images != 0) {
				t.Errorf("unexpected image count: %d", images)
			}
			for _, want := range tt.text {
				if strings.Count(visible.String(), want) != 1 {
					t.Errorf("expected %q once", want)
				}
			}
		})
	}
}
