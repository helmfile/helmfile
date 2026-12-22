package argparser

import "strings"

type keyVal struct {
	key       string
	val       string
	hasEquals bool
}
type argMap struct {
	m     map[string][]*keyVal
	flags []string
}

// isNewFlag checks if the given arg is a new flag
func isNewFlag(flag string) bool {
	return strings.HasPrefix(flag, "--") || strings.HasPrefix(flag, "-")
}

// removeEmptyArgs removes empty args from the given args
func removeEmptyArgs(args []string) []string {
	var newArgs []string
	for _, arg := range args {
		if len(arg) > 0 {
			newArgs = append(newArgs, arg)
		}
	}
	return newArgs
}

// SetArg records a flag and its value in the map, registering the flag on first sight.
// hasEquals is true when the flag was spelled `--k=v` or `--k=`, and false when the value was
// separated by a space or absent, so that CollectArgs can reproduce the original spelling instead
// of collapsing an explicitly empty value to a bare flag.
func (a *argMap) SetArg(flag, arg string, hasEquals bool) {
	if len(flag) == 0 {
		return
	}
	if _, exists := a.m[flag]; !exists {
		a.flags = append(a.flags, flag)
	}
	a.m[flag] = append(a.m[flag], &keyVal{key: flag, val: arg, hasEquals: hasEquals})
}

// newArgMap creates a new argMap
func newArgMap() *argMap {
	return &argMap{m: map[string][]*keyVal{}}
}

// splitArgs splits args on spaces. A value wrapped in quotes is kept in one piece:
// a quote counts only when it starts a word ("--description "a b"") or follows "="
// ("--description="a b"", "key="a b""), its closing quote is the next quote of the
// same kind, and that closing quote ends the word. The quotes are dropped when the
// value contains spaces, so that helm receives it as one argument, and kept
// otherwise. Any other quote, and every backslash, is left as is.
func splitArgs(args string) []string {
	var tokens []string
	var token strings.Builder
	for i := 0; i < len(args); i++ {
		c := args[i]
		if c == ' ' {
			tokens = append(tokens, token.String())
			token.Reset()
			continue
		}
		if c == '"' || c == '\'' {
			if value, end, ok := quotedValue(args, i, token.Len() == 0); ok {
				token.WriteString(value)
				i = end - 1
				continue
			}
		}
		token.WriteByte(c)
	}
	return append(tokens, token.String())
}

// quotedValue returns the value wrapped by the quote at args[i], and end, the
// position just after its closing quote, when that quote wraps a value: it starts
// the word or follows "=", the next quote of the same kind closes it, and that
// closing quote ends the word. The quotes are part of the value unless the value
// contains spaces.
func quotedValue(args string, i int, wordStart bool) (value string, end int, ok bool) {
	if !wordStart && args[i-1] != '=' {
		return "", 0, false
	}
	closing := strings.IndexByte(args[i+1:], args[i])
	if closing < 0 {
		return "", 0, false
	}
	end = i + closing + 2
	if end != len(args) && args[end] != ' ' {
		return "", 0, false
	}
	value = args[i+1 : end-1]
	if !strings.Contains(value, " ") {
		value = args[i:end]
	}
	return value, end, true
}

// analyzeArgs records the flags among the given helm args words, and their
// values, in am. A word that does not start with "-" is the value of the flag
// before it; without a flag before it, the word is dropped.
func analyzeArgs(am *argMap, args []string) {
	for index, arg := range args {
		if !isNewFlag(arg) {
			continue
		}
		name, value, hasEquals := strings.Cut(arg, "=")
		if hasEquals {
			am.SetArg(name, value, true)
			continue
		}
		if index+1 < len(args) && !isNewFlag(args[index+1]) {
			am.SetArg(arg, args[index+1], false)
			continue
		}
		am.SetArg(arg, "", false)
	}
}

// CollectArgs parses a space-separated string of helm args, such as the value of
// the --args flag, into the flags it holds: each flag followed by its value when
// it has one, in the order they appear.
func CollectArgs(args string) []string {
	return CollectArgsList([]string{args})
}

// CollectArgsList parses the given strings of helm args, such as the entries of a
// helmDefaults list, into the flags they hold: each flag followed by its value when
// it has one, in the order they appear. Every entry is split on its own, so that a
// value with spaces written as the entry after its flag stays in one piece.
func CollectArgsList(argsList []string) []string {
	var tokens []string
	for _, entry := range argsList {
		tokens = append(tokens, splitListEntry(entry)...)
	}

	argsMap := newArgMap()
	analyzeArgs(argsMap, removeEmptyArgs(tokens))

	var argArr []string
	for _, flag := range argsMap.flags {
		for _, obj := range argsMap.m[flag] {
			switch {
			case obj.hasEquals:
				argArr = append(argArr, obj.key+"="+obj.val)
			case obj.val != "":
				argArr = append(argArr, obj.key, obj.val)
			default:
				argArr = append(argArr, obj.key)
			}
		}
	}
	return argArr
}

// splitListEntry splits one entry of a helmDefaults list into words. An entry that
// starts with "-" is a string of helm args, split as the --args flag is. Any other
// entry is the value of the flag in the entry before it: it is kept whole when it
// contains spaces, so that they stay in the value, and split otherwise, so that
// quotes wrapping it are dropped.
func splitListEntry(entry string) []string {
	if strings.HasPrefix(entry, "-") {
		return splitArgs(entry)
	}
	words := splitArgs(entry)
	switch {
	case len(words) == 1:
		return words
	case strings.TrimSpace(entry) == "":
		return nil
	}
	return []string{entry}
}
