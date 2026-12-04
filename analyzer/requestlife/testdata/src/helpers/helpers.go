// Package helpers is called from the handlers in package leaks, so what its
// functions do reaches them through facts.
package helpers

var last string

func Remember(s string) { last = s } // want Remember:"param 0 stored in package-level variable last"

func Spawn(f func()) { go f() } // want Spawn:"param 0 used by a goroutine that is never waited for"

func Trim(s string) string { // want Trim:"result 0 <- param 0"
	for len(s) > 0 && s[0] == ' ' {
		s = s[1:]
	}
	return s
}

func Copy(s string) string { return string([]byte(s)) }

type Box struct{ v string }

func Wrap(s string) *Box { return &Box{v: s} } // want Wrap:"result 0 holds param 0"

func Fill(dst *string, s string) { *dst = s } // want Fill:"param 1 -> param 0"
