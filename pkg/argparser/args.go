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

// splitArgs splits args on spaces, keeping a quoted value that contains spaces
// in one piece and without its quotes. A quote counts only when it starts a word
// or follows "=" and its closing quote ends the word. Any other quote, and every
// backslash, is left as is.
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
		if (c == '"' || c == '\'') && (i == 0 || args[i-1] == ' ' || args[i-1] == '=') {
			if length := strings.IndexByte(args[i+1:], c); length >= 0 {
				end := i + length + 2 // first byte after the closing quote
				if end == len(args) || args[end] == ' ' {
					if value := args[i+1 : end-1]; strings.Contains(value, " ") {
						token.WriteString(value)
					} else {
						token.WriteString(args[i:end])
					}
					i = end - 1
					continue
				}
			}
		}
		token.WriteByte(c)
	}
	return append(tokens, token.String())
}

func analyzeArgs(am *argMap, args string) {
	argsVals := removeEmptyArgs(splitArgs(args))
	for index, arg := range argsVals {
		if len(arg) == 0 {
			continue
		}
		if isNewFlag(arg) {
			argVal := strings.SplitN(arg, "=", 2)
			if len(argVal) > 1 {
				name := argVal[0]
				value := argVal[1]
				am.SetArg(name, value, true)
			} else {
				// check if next value is arg to flag
				if index+1 < len(argsVals) {
					nextVal := argsVals[index+1]
					if isNewFlag(nextVal) {
						am.SetArg(arg, "", false)
					} else {
						am.SetArg(arg, nextVal, false)
					}
				} else {
					am.SetArg(arg, "", false)
				}
			}
		}
	}
}

func CollectArgs(args string) []string {
	argsMap := newArgMap()
	analyzeArgs(argsMap, args)
	var argArr []string
	for _, flag := range argsMap.flags {
		val := argsMap.m[flag]

		for _, obj := range val {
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
