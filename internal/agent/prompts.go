package agent

import (
	"embed"
	"fmt"
)

// instructions holds the agent's instructions for each request, given to it
// inline with the request.
//
//go:embed instructions/*.md
var instructions embed.FS

func instruction(name string) string {
	data, err := instructions.ReadFile("instructions/" + name + ".md")
	if err != nil {
		panic("no instructions for " + name)
	}
	return string(data)
}

const preamble = `You are the review agent for this repository, running headless for a
developer who reviews code in Neovim. Nobody can answer questions mid-run, so
make reasonable choices and mention them in your final message.

All review data lives in the revai store and is reached only through the
revai CLI (run ` + "`revai --help`" + `). You cannot edit files. Threads are listed
with ` + "`revai list`" + ` and read with ` + "`revai show`" + `; you write with
` + "`revai new --as agent`" + ` and ` + "`revai reply THREAD --as agent`" + `, passing the
body on stdin with a quoted heredoc:

    revai reply 1a2b3c --as agent <<'EOF'
    The body, in markdown.
    EOF

Messages from remote:<user> authors are the public Bitbucket conversation;
everything else is private between you and the developer.
`

const prBrief = `There is a change under review: HEAD has commits beyond %[1]s.

First, write the brief of the change. Read ` + "`git diff %[1]s...HEAD`" + ` and
enough surrounding code to understand it, then save the brief with
` + "`revai context --set`" + ` (body on stdin): base and head sha, the purpose of the
change, each touched file with one line on what changed, and the areas of
risk. Keep it under 60 lines, hard-wrapped at 80.
`

const exploreBrief = `There is no change under review: HEAD has no commits beyond %[1]s. The
developer's threads are questions asked while learning this project, not
review findings. Answer them as explanations: how the code works, why it is
shaped that way, and where to look next.

First, write an orientation brief. Read the threads (` + "`revai show --all`" + `)
and the code each one points at, then save the brief with
` + "`revai context --set`" + ` (body on stdin): what the project does, the main
modules involved and how they fit together, and recurring themes in the
questions. Start it with ` + "`Mode: explore`" + `, keep it under 60 lines, hard-wrapped
at 80.
`

// BootstrapPrompt starts a new session: the agent's ground rules and the
// brief it writes before its first request.
func BootstrapPrompt(mode, base string) string {
	brief := prBrief
	if mode == "explore" {
		brief = exploreBrief
	}
	return preamble + "\n" + fmt.Sprintf(brief, base) + "\nThen do the following request.\n"
}

// RequestPrompt is the instruction for one request in the session, with the
// request's built-in instructions inline.
func RequestPrompt(req Request) string {
	const fresh = "If HEAD (`git rev-parse HEAD`) has moved past the head in your brief " +
		"(`revai context`), update the brief first.\n\n"
	name, task := "reply", "Answer every thread waiting on you (`revai list --waiting-on agent`); "+
		"re-read the list, since it may have changed since your last request."
	if req == Review {
		name, task = "review", "Review the change."
	}
	return fresh + task + " Follow these instructions:\n\n<instructions>\n" + instruction(name) + "</instructions>\n"
}
