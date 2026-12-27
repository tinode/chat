package types

import "testing"

func TestParseTopicCat(t *testing.T) {
	valid := map[string]TopicCat{
		"usrABC": TopicCatMe, "p2pABC": TopicCatP2P, "grpABC": TopicCatGrp, "chnABC": TopicCatGrp,
		"fndABC": TopicCatFnd, "sys": TopicCatSys, "slfABC": TopicCatSlf,
	}
	for name, want := range valid {
		if got, ok := ParseTopicCat(name); !ok || got != want {
			t.Errorf("ParseTopicCat(%q) = %v, %v; want %v, true", name, got, ok, want)
		}
	}
	for _, name := range []string{"", "a", "ab", "xyz", "xyzabc", "new123"} {
		if _, ok := ParseTopicCat(name); ok {
			t.Errorf("ParseTopicCat(%q) succeeded; want failure", name)
		}
	}
}
