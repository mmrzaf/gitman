package main

import (
	"errors"
	"io"
	"os"
	"strings"

	"github.com/mmrzaf/gitman/internal/ci"
)

// verbOptions are the flags of the commands a checkout uses, for
// completion.
var verbOptions = map[string][]string{
	"status":      {"--json", "--remote"},
	"deployments": {"--json", "--remote"},
	"runs":        {"--json", "--ref", "--remote", "--status", "--target"},
	"wait":        {"--json", "--remote"},
	"log":         {"--remote", "--step"},
	"run":         {"--again", "--cancel", "--json", "--remote"},
}

func runCompletion(args []string) error {
	if len(args) != 1 || args[0] != "bash" {
		return errors.New("usage: gitman completion bash")
	}
	_, err := io.WriteString(os.Stdout, bashCompletion())
	return err
}

// bashCompletion is the script bash completes gitman's commands with.
//
// Branch and tag names come from other people and may hold any character
// a shell acts on, so they are compared and quoted here instead of being
// passed to compgen -W, which expands the words it is given.
func bashCompletion() string {
	const refs = "git for-each-ref --format='%(refname:lstrip=2)' refs/heads refs/tags 2>/dev/null"
	statuses := make([]string, len(ci.Statuses))
	for i, s := range ci.Statuses {
		statuses[i] = string(s)
	}
	var b strings.Builder
	line := func(parts ...string) { b.WriteString(strings.Join(parts, "") + "\n") }
	line(`_gitman() {
  local cur=${COMP_WORDS[COMP_CWORD]} prev=${COMP_WORDS[COMP_CWORD-1]} word
  COMPREPLY=()
  while IFS= read -r word; do
    [[ $word == "$cur"* ]] && COMPREPLY+=("$(printf '%q' "$word")")
  done < <(_gitman_words)
}
_gitman_words() {
  case $prev in
    --remote) git remote 2>/dev/null; return ;;`)
	line("    --ref) ", refs, "; return ;;")
	line("    --status) ", printWords(statuses), "; return ;;")
	line("  esac")
	line("  if (( COMP_CWORD == 1 )); then ", printWords(sortedKeys(commands)), "; return; fi")
	line("  case ${COMP_WORDS[1]} in")
	for _, name := range sortedKeys(verbOptions) {
		words := printWords(verbOptions[name])
		if name == "run" {
			words += "; " + refs
		}
		line("    ", name, ") ", words, " ;;")
	}
	line("    completion) echo bash ;;")
	line("    admin)")
	line("      if (( COMP_CWORD == 2 )); then ", printWords(append(sortedKeys(adminGroups), "migrate")), "; return; fi")
	line("      (( COMP_CWORD == 3 )) || return")
	line("      case ${COMP_WORDS[2]} in")
	for _, group := range sortedKeys(adminGroups) {
		line("        ", group, ") ", printWords(sortedKeys(adminGroups[group])), " ;;")
	}
	line("      esac ;;\n  esac\n}\ncomplete -o default -F _gitman gitman")
	return b.String()
}

func printWords(words []string) string {
	return `printf '%s\n' ` + strings.Join(words, " ")
}
