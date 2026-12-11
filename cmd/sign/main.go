// Command sign makes the Sigstore bundles a spin-stack release publishes beside its files (package
// sign): keyless, as the GitHub Actions workflow it runs in, with an ECDSA P-384 key, on Sigstore's
// public instance, each verified under go-tools' pinned trusted root before it is written. It is
// what cosign sign-blob and attest-blob did, which make an attestation only with P-256. Outside a
// job with id-token: write it refuses.
//
//	sign blob dist/*                                                     # <file>.sigstore.json
//	sign attest -type slsaprovenance1 -predicate provenance.json dist/* # <file>.provenance.sigstore.json
//	sign attest -type cyclonedx -predicate f.cdx.json f                 # <file>.cdx.sigstore.json
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/spin-stack/go-tools/internal/interrupt"
	"github.com/spin-stack/go-tools/sign"
)

func main() {
	os.Exit(run(interrupt.Context(), os.Args[1:], publicGood, os.Stdout, os.Stderr)) // mutate-exempt: the process's own arguments and Sigstore; run is what the tests drive
}

// publicGood is Sigstore's public instance, as the job this runs in.
func publicGood() (sign.Sigstore, error) {
	token, err := sign.GitHub(os.Getenv)
	if err != nil {
		return sign.Sigstore{}, err
	}
	return sign.PublicGood(token)
}

const usage = "sign: usage: sign blob <file>... | sign attest -type slsaprovenance1|cyclonedx -predicate <file> <file>..."

// run answers the exit status: 0 every file signed, its bundle's name on a line, 2 not.
func run(ctx context.Context, args []string, sigstore func() (sign.Sigstore, error), stdout, stderr io.Writer) int {
	if len(args) == 0 || (args[0] != "blob" && args[0] != "attest") {
		say(stderr, usage)
		return 2
	}
	fs := flag.NewFlagSet("sign "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	kind := fs.String("type", "", "attest: the attestation, slsaprovenance1 or cyclonedx, as cosign's --type names it")
	predicatePath := fs.String("predicate", "", "attest: the predicate, a JSON object")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	files := fs.Args()
	if len(files) == 0 {
		say(stderr, usage)
		return 2
	}
	var (
		p         sign.Predicate
		predicate []byte
	)
	if args[0] == "attest" {
		var err error
		if p, err = sign.PredicateNamed(*kind); err != nil {
			say(stderr, err)
			return 2
		}
		if predicate, err = os.ReadFile(*predicatePath); err != nil {
			say(stderr, "sign: the predicate:", err)
			return 2
		}
	} else if *kind != "" || *predicatePath != "" {
		say(stderr, "sign: blob takes no -type or -predicate: a signature is of the file alone")
		return 2
	}
	s, err := sigstore()
	if err != nil {
		say(stderr, err)
		return 2
	}
	for _, f := range files {
		var out string
		if args[0] == "attest" {
			out, err = s.AttestFile(ctx, f, p, predicate)
		} else {
			out, err = s.File(ctx, f)
		}
		if err != nil {
			say(stderr, err)
			return 2
		}
		say(stdout, out)
	}
	return 0
}

// say writes one line. A line that cannot be written changes no exit status, which is the answer.
func say(w io.Writer, a ...any) { _, _ = fmt.Fprintln(w, a...) }
