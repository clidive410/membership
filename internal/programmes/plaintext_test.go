package programmes

import "testing"

func TestPlainText(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"empty", "  \n", ""},
		{"emphasis", "Bring a **DSMB** and a *torch*.", "Bring a DSMB and a torch."},
		{"line break kept", "Meet at 8am.\nBoat leaves at 9.", "Meet at 8am.\nBoat leaves at 9."},
		{"paragraphs", "One.\n\nTwo.", "One.\n\nTwo."},
		{"link", "See [the site](https://example.org/a) first.", "See the site (https://example.org/a) first."},
		{"bare address", "Book at https://example.org/b now", "Book at https://example.org/b now"},
		{"mail link", "[bea@example.org](mailto:bea@example.org)", "bea@example.org"},
		{"list", "Kit:\n\n- mask\n- fins", "Kit:\n\n• mask\n• fins"},
		{"ordered list", "3. three\n4. four", "3. three\n4. four"},
		{"html dropped", "Hello <b>there</b> <script>alert(1)</script>", "Hello there alert(1)"},
		{"image", "![a wreck](https://example.org/w.jpg)", "a wreck"},
		{"code", "Use `27SPAIN` as the reference", "Use 27SPAIN as the reference"},
	} {
		if got := PlainText(c.in); got != c.want {
			t.Errorf("%s: PlainText(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}
