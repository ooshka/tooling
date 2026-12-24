package agent

import "strings"

// review has the agent review the change and open its own threads.
var review = kind{
	request:     Review,
	needsChange: true,
	writeTask: func(b *strings.Builder, _ Input) {
		b.WriteString("\nReview the change.\n")
	},
}
