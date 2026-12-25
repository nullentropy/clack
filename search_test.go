package main

import (
	"context"
	"strings"
	"testing"

	"github.com/nullentropy/clack/chat"
)

func TestFindPattern(t *testing.T) {
	marked := func(text string, words []string, query string) string {
		var got []string
		for _, p := range findPieces(text, findPattern(words, query)) {
			if p.match {
				got = append(got, p.text)
			}
		}
		return strings.Join(got, ",")
	}
	text := "Deployed the drive. Redeploying drives, DEPLOY!"
	if got := marked(text, []string{"deployed", "deploy"}, "deploying"); got != "Deployed,DEPLOY" {
		t.Errorf("slack's words: %q", got)
	}
	if got := marked(text, nil, `Drive -deploy in:#engineering "the"`); got != "the,drive,drives" {
		t.Errorf("the query's terms: %q", got)
	}
	if findPattern(nil, "in:#general -x") != nil {
		t.Error("a query of only modifiers marks something")
	}
}

func TestSwitchMatches(t *testing.T) {
	store := chat.NewStore(&chat.Demo{}, t.TempDir())
	if err := store.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	w := &window{store: store}
	w.directory, _ = store.Browse(context.Background())
	if got := w.switchMatches("ra"); len(got) == 0 || got[0] != "join:random" {
		t.Fatalf("ra → %v, want the unjoined #random", got)
	}
	if got := w.switchMatches("gen"); len(got) != 1 || got[0] != "C1" {
		t.Fatalf("gen → %v, want only the joined #general", got)
	}
}
