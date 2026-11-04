// Command conduit opens an AWS SSM or Azure Bastion port-forwarding session.
package main

import (
	"log"

	"conduit/internal/cli"
	"conduit/internal/conduit"
)

func main() {
	if err := cli.NewRootCmd(conduit.Run).Execute(); err != nil {
		log.Fatal(err)
	}
}
