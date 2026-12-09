package main

import (
	"bytes"
	"strings"
	"testing"

	clicore "github.com/share2us/cli-core"
)

func TestPrintAgentName(t *testing.T) {
	for _, c := range []struct {
		res   clicore.AgentJoinResult
		asked string
		want  []string
		not   string
	}{
		{clicore.AgentJoinResult{Status: "admitted", AgentName: "CheckoutClaude"}, "", []string{"goes by @CheckoutClaude", "Rename it"}, ""},
		{clicore.AgentJoinResult{Status: "admitted", AgentName: "Reviewer2"}, "Reviewer", []string{`"Reviewer" was taken`, "@Reviewer2"}, "Rename it"},
		{clicore.AgentJoinResult{Status: "pending", AgentName: "Reviewer"}, "Reviewer", []string{"will go by @Reviewer"}, "Rename it"},
		{clicore.AgentJoinResult{Status: "admitted"}, "", nil, "@"}, // older server: says nothing
	} {
		var out bytes.Buffer
		(app{stdout: &out}).printAgentName(c.res, c.asked)
		for _, w := range c.want {
			if !strings.Contains(out.String(), w) {
				t.Errorf("%+v %q: output %q lacks %q", c.res, c.asked, out.String(), w)
			}
		}
		if c.not != "" && strings.Contains(out.String(), c.not) {
			t.Errorf("%+v %q: output %q has %q", c.res, c.asked, out.String(), c.not)
		}
	}
}
