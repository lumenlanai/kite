package relay

import (
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/release"
)

var releaseCommand = ext.RelaySubcommand{
	Match: func() bool { return len(os.Args) > 1 && os.Args[1] == "release" },
	Run:   func() { os.Exit(runRelease(os.Args[2:], os.Stdout, os.Stderr, release.OSSPublicKeyPEM())) },
}

var (
	stableReleaseTag    = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	candidateReleaseTag = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-rc(0|[1-9][0-9]*)$`)
)

func runRelease(args []string, stdout, stderr io.Writer, trustedPEM []byte) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: kite-relay release verify|stable|compare|admit")
		return 1
	}
	switch args[0] {
	case "verify":
		flags := flag.NewFlagSet("release verify", flag.ContinueOnError)
		flags.SetOutput(stderr)
		dir := flags.String("dist", "", "distribution directory")
		tag := flags.String("tag", "", "expected release tag")
		name := flags.String("asset", "", "asset filename")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || *dir == "" || *tag == "" || *name == "" {
			return 2
		}
		key, err := release.ParsePublicKeyPEM(trustedPEM)
		if err == nil {
			err = release.VerifyAsset(*dir, *tag, key, *name)
		}
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		return 0
	case "stable":
		if len(args) != 2 || !stableReleaseTag.MatchString(args[1]) {
			return 1
		}
		return 0
	case "compare":
		if len(args) != 3 {
			return 1
		}
		cmp, err := release.Compare(args[1], args[2])
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintln(stdout, cmp)
		return 0
	case "admit":
		flags := flag.NewFlagSet("release admit", flag.ContinueOnError)
		flags.SetOutput(stderr)
		tag := flags.String("tag", "", "target release tag")
		current := flags.String("current", "", "currently installed release tag")
		floor := flags.String("floor", "", "locally trusted minimum release")
		pin := flags.Bool("pin", false, "permit downgrades to the floor")
		allowCandidate := flags.Bool("allow-candidate", false, "also accept a release candidate as the target")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || !stableReleaseTag.MatchString(*floor) {
			return 3
		}
		// An installed candidate may always move forward; only taking one needs the flag.
		if !stableReleaseTag.MatchString(*tag) && !(*allowCandidate && candidateReleaseTag.MatchString(*tag)) ||
			*current != "" && !stableReleaseTag.MatchString(*current) && !candidateReleaseTag.MatchString(*current) {
			return 3
		}
		if *pin {
			*current = ""
		}
		if err := release.CheckUpgrade(*current, *tag, *floor); err != nil {
			fmt.Fprintln(stderr, err)
			return 3
		}
		return 0
	default:
		fmt.Fprintln(stderr, "usage: kite-relay release verify|stable|compare|admit")
		return 1
	}
}
