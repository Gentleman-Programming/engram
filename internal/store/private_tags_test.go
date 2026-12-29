package store

import (
	"strings"
	"testing"
)

func TestAddPromptRedactsNestedPrivateBlocks(t *testing.T) {
	long := strings.Repeat("b", 2100)
	for _, tc := range []struct{ name, content, want string }{
		{"nested", "a <private>x <private>y</private>" + long + " PIN=42</private> z", "a [REDACTED] z"},
		{"separate blocks keep the text between them", "a <PRIVATE>x</private> b <private>y</Private> c", "a [REDACTED] b [REDACTED] c"},
		{"extra opening tag", "a <private>x <private>y</private> b", "a [REDACTED] b"},
		{"loose opening tag keeps later public text", "a <private> tag <private>x</private> keep <private>y</private> b", "a [REDACTED] keep [REDACTED] b"},
		{"unpaired tags", "a </private> b <private>c", "a </private> b <private>c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			if err := s.CreateSession("private-tags", "engram", "/tmp/engram"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.AddPrompt(AddPromptParams{SessionID: "private-tags", Project: "engram", Content: tc.content}); err != nil {
				t.Fatal(err)
			}
			prompts, err := s.RecentPrompts("engram", 1)
			if err != nil || len(prompts) != 1 {
				t.Fatalf("prompts = %v, err = %v", prompts, err)
			}
			if prompts[0].Content != tc.want {
				t.Fatalf("content = %q, want %q", prompts[0].Content, tc.want)
			}
		})
	}
}
