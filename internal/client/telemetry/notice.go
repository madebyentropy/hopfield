//go:build !js

package telemetry

import (
	"io"

	"github.com/madebyentropy/tnl/internal/clioutput"
)

type Notice struct {
	Summary, DetailsURL, DisableCommand string
}

var reportingNotice = Notice{
	Summary:        "tnl sends installation-linked activity to tnl.dev. Hosted development also reports usage and connection results.",
	DetailsURL:     "https://tnl.dev/docs/cli#telemetry",
	DisableCommand: "tnl telemetry off",
}

func (n Notice) Write(output io.Writer) error {
	return clioutput.Write(output, clioutput.Message{Blocks: []clioutput.Block{
		clioutput.Notice(clioutput.Text(n.Summary),
			clioutput.Line("Details: "+n.DetailsURL),
			clioutput.Line("Disable: "+n.DisableCommand)),
	}})
}
