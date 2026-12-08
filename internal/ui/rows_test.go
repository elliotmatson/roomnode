package ui

import (
	"net/url"
	"strconv"
	"testing"
)

// Rows the browser adds get indexes after the page's; high indexes are
// kept, in order, and the row count is capped.
func TestTableHighRowIndexes(t *testing.T) {
	cur := current(t)
	form := url.Values{
		"name":            {"x"},
		"users.0.name":    {"mon"},
		"users.0.role":    {"primary"},
		"users.1000.name": {"added"},
		"users.1000.role": {"secondary"},
		"users.1001.name": {"later"},
		"users.1001.role": {"secondary"},
	}
	got, errs := Parse("", testFields, cur, form)
	if errs != nil {
		t.Fatal(errs)
	}
	rows := got["users"].([]any)
	if len(rows) != 3 || rows[1].(map[string]any)["name"] != "added" || rows[2].(map[string]any)["name"] != "later" {
		t.Fatalf("rows = %v", rows)
	}

	big := url.Values{"name": {"x"}}
	for i := 0; i < maxRows+50; i++ {
		big.Set("users."+strconv.Itoa(i)+".name", "u"+strconv.Itoa(i))
	}
	got, _ = Parse("", testFields, cur, big)
	if n := len(got["users"].([]any)); n > maxRows {
		t.Fatalf("%d rows kept, cap %d", n, maxRows)
	}
}
