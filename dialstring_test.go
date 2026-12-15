package modem

import "testing"

func TestFormatDialString_PreservesHayesModifiers(t *testing.T) {
	cases := []struct{ in, want string }{
		// Localised international form must keep the W (wait for dial tone).
		{"8W10W49-30-1234567", "8W10W49301234567"},
		{"8-812-1112222", "88121112222"},
		{"1234567", "1234567"},
		{"9,1234567", "9,1234567"}, // PBX outside-line pause
		{"+7 (495) 123-45-67", "+74951234567"},
		{"123;", "123;"},         // return to command mode
		{"*70,1234", "*70,1234"}, // disable call-waiting then dial
		{"55!123", "55!123"},     // hook flash
	}
	for _, c := range cases {
		if got := FormatDialString(c.in); got != c.want {
			t.Errorf("FormatDialString(%q)=%q want %q", c.in, got, c.want)
		}
	}
}

func TestFormatDialString_Idempotent(t *testing.T) {
	for _, in := range []string{"8W10W49301234567", "9,1234567", "+74951234567"} {
		once := FormatDialString(in)
		if twice := FormatDialString(once); twice != once {
			t.Errorf("not idempotent: %q → %q → %q", in, once, twice)
		}
	}
}

// FormatPhoneNumber is the contrast case: it strips the W and would
// mis-dial a localised international number. This pins WHY the dial path
// must use FormatDialString.
func TestFormatPhoneNumber_StripsW(t *testing.T) {
	if got := FormatPhoneNumber("8W10W495"); got != "810495" {
		t.Errorf("FormatPhoneNumber(%q)=%q want %q (documents the mangling)", "8W10W495", got, "810495")
	}
}
