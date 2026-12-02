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

func analyzeArgs(am *argMap, args string) {
	argsVals := removeEmptyArgs(strings.Split(args, " "))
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
