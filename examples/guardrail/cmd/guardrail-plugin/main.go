// Guardrail-plugin serves the guardrail plugin as a plugin process.
package main

import (
	"log"

	"go.majorcontext.com/harness/examples/guardrail/internal/guard"
	"go.majorcontext.com/harness/plugin"
)

func main() {
	if err := plugin.Serve(guard.Plugin); err != nil {
		log.Fatal(err)
	}
}
