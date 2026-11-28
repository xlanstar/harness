package skill_test

import (
	"testing"

	"github.com/futurenestit/harness/extension/skill"
)

func TestParse(t *testing.T) {
	tests := []struct {
		name, in string
		want     skill.Skill
	}{
		{
			name: "plain",
			in:   "---\nname: pdf\ndescription: Fill PDF forms. Use for: forms # comment\n---\n\n# PDF\n\nSteps.\n",
			want: skill.Skill{Name: "pdf", Description: "Fill PDF forms. Use for: forms", Body: skill.Text("# PDF\n\nSteps.")},
		},
		{
			name: "plain multi-line, CRLF, BOM, other keys",
			in: "\ufeff---\r\nname: pdf\r\nlicense: MIT\r\nmetadata:\r\n  author: me\r\nallowed-tools:\r\n- Read\r\n" +
				"description: Fill\r\n  PDF forms.\r\n---\r\nBody\r\n",
			want: skill.Skill{Name: "pdf", Description: "Fill PDF forms.", Body: skill.Text("Body")},
		},
		{
			name: "quoted",
			in:   "---\nname: 'it''s'\ndescription: \"Say \\\"hi\\\": now\" # comment\n---\n",
			want: skill.Skill{Name: "it's", Description: `Say "hi": now`, Body: skill.Text("")},
		},
		{
			name: "folded block",
			in:   "---\ndescription: >-\n  Line one\n  line two.\n\n  Next.\ndisable-model-invocation: true\n---\nBody",
			want: skill.Skill{Description: "Line one line two.\nNext.", Body: skill.Text("Body"), DisableModelInvocation: true},
		},
		{
			name: "literal block",
			in:   "---\ndescription: |\n  a\n    b\n---\n",
			want: skill.Skill{Description: "a\n  b", Body: skill.Text("")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := skill.Parse([]byte(tt.in))
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("Parse =\n%#v\nwant\n%#v", got, tt.want)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	tests := map[string]string{
		"no frontmatter":   "# Title\n",
		"unterminated":     "---\ndescription: x\n",
		"no description":   "---\nname: x\n---\n",
		"bad line":         "---\ndescription: x\njunk\n---\n",
		"bad quote":        "---\ndescription: \"x\n---\n",
		"text after quote": "---\ndescription: 'x' y\n---\n",
		"bad boolean":      "---\ndescription: x\ndisable-model-invocation: maybe\n---\n",
	}
	for name, in := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := skill.Parse([]byte(in)); err == nil {
				t.Fatal("Parse succeeded")
			}
		})
	}
}
