package media

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"
	"sync"
)

// confineProgram is scripts/confine.c in the image. Whoever finds a mistake in one of
// the many libraries that read photos must not get at the rest of the gallery with it.
// Without the program, tests on a computer without the image still work. The gallery
// itself does not start then, see Confinement.
var confineProgram = sync.OnceValue(findConfine)

func findConfine() string {
	program, err := exec.LookPath("carlina-confine")
	if err != nil {
		return ""
	}
	return program
}

// confineNotStarted is its exit status when it has not started the program.
const confineNotStarted = 125

// privatePrefix begins the names of all folders in which programs can write. Somebody
// can keep a colour profile or a model in a folder that is called carlina-something, so
// it says more than that.
const privatePrefix = "carlina-for-one-photo-"

// privateFolder makes a folder for the files of one photo.
func privateFolder(root, purpose string) (string, error) {
	return os.MkdirTemp(root, privatePrefix+purpose+"-")
}

// Confinement returns an error if programs that open photos would run with all rights
// of the gallery, and false if this computer cannot keep them away from its files.
// They have no connection to anything even then. Everything that opens photos asks this
// when it starts, and does not go on after an error.
func Confinement(ctx context.Context) (files bool, err error) {
	program := findConfine()
	if program == "" {
		return false, errors.New("the program carlina-confine was not found")
	}
	err = exec.CommandContext(ctx, program, "--check").Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("carlina-confine does not work: %w", err)
	}
	return true, nil
}

// launch returns the command for a program that opens photos. It does not see the
// settings of the gallery, among which are secrets. Of all files, it gets those that
// its arguments name, and the private folders in which they are.
func launch(ctx context.Context, program string, arguments ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, program, arguments...)
	command.Dir = "/"
	command.Env = []string{"LC_ALL=C", "LANG=C", "PATH=/usr/bin:/bin"}
	limits, temporary := limitsFor(arguments)
	if temporary != "" {
		command.Env = append(command.Env, "TMPDIR="+temporary)
	}
	if confine := confineProgram(); confine != "" && command.Err == nil {
		command.Args = slices.Concat([]string{confine}, limits, []string{command.Path}, arguments)
		command.Path = confine
	}
	return command
}

// limitsFor returns the options for confineProgram, and the folder for temporary files.
// An argument that is a path can have options for libvips in brackets behind it.
func limitsFor(arguments []string) (options []string, temporary string) {
	seen := map[string]bool{}
	for _, argument := range arguments {
		name, _, _ := strings.Cut(argument, "[")
		if !path.IsAbs(name) {
			continue
		}
		option := "-r"
		if folder := path.Dir(name); strings.HasPrefix(path.Base(folder), privatePrefix) {
			option, name = "-w", folder
			temporary = cmp.Or(temporary, folder)
		}
		if !seen[name] {
			seen[name] = true
			options = append(options, option, name)
		}
	}
	return options, temporary
}

// notStarted says that a program is missing or could not be started. The system says it
// with a fs.PathError, for example if confineProgram was there and is gone now.
func notStarted(err error, output []byte) bool {
	var missing *exec.Error
	var refused *fs.PathError
	var exit *exec.ExitError
	return errors.As(err, &missing) || errors.As(err, &refused) ||
		errors.As(err, &exit) && exit.ExitCode() == confineNotStarted && bytes.Contains(output, []byte("carlina-confine: "))
}
