package pin

import "testing"

func TestCheck(t *testing.T) {
	cases := []struct {
		name     string
		expected string
		got      string
		want     bool
	}{
		{"exact", "123456", "123456", true},
		{"spaces", "123456", " 123 456 ", true},
		{"wrong", "123456", "123457", false},
		{"empty presented", "123456", "", false},
		{"empty presented spaces", "123456", "   ", false},
		{"empty expected allows all", "", "whatever", true},
		{"prefix not enough", "123456", "1234", false},
		{"longer than expected", "1234", "12345", false},
	}
	for _, c := range cases {
		if got := Check(c.expected, c.got); got != c.want {
			t.Errorf("%s: Check(%q, %q) = %v, want %v", c.name, c.expected, c.got, got, c.want)
		}
	}
}
