package vtab

// fts5PorterStem applies the FTS5 "porter" tokenizer stemmer
// (sqlite3.c fts5Porter*, generated from mkportersteps.tcl) to one
// lower-cased token. Tokens shorter than 3 or longer than 64 bytes pass
// through unchanged, exactly like the reference.
func fts5PorterStem(token string) string {
	if len(token) < 3 || len(token) > 64 {
		return token
	}
	buf := []byte(token)
	n := len(buf)

	// Step 1a.
	if buf[n-1] == 's' {
		if buf[n-2] == 'e' {
			if (n > 4 && buf[n-4] == 's' && buf[n-3] == 's') || (n > 3 && buf[n-3] == 'i') {
				n -= 2
			} else {
				n--
			}
		} else if buf[n-2] != 's' {
			n--
		}
	}

	// Step 1b.
	if fts5PorterStep1B(buf[:n], &n) {
		if !fts5PorterStep1B2(buf[:n], &n) && n > 0 {
			c := buf[n-1]
			if n >= 2 && !fts5PorterIsVowel(c, false) && c != 'l' && c != 's' && c != 'z' && c == buf[n-2] {
				n--
			} else if fts5Porter_MEq1(buf[:n], n) && fts5Porter_Ostar(buf[:n], n) {
				buf[n] = 'e'
				n++
			}
		}
	}

	// Step 1c.
	if n > 0 && buf[n-1] == 'y' && fts5Porter_Vowel(buf[:n-1], n-1) {
		buf[n-1] = 'i'
	}

	// Steps 2 through 4.
	fts5PorterStep2(buf[:n], &n)
	fts5PorterStep3(buf[:n], &n)
	fts5PorterStep4(buf[:n], &n)

	// Step 5a.
	if n > 0 && buf[n-1] == 'e' {
		if fts5Porter_MGt1(buf[:n-1], n-1) || (fts5Porter_MEq1(buf[:n-1], n-1) && !fts5Porter_Ostar(buf[:n-1], n-1)) {
			n--
		}
	}

	// Step 5b.
	if n > 1 && buf[n-1] == 'l' && buf[n-2] == 'l' && fts5Porter_MGt1(buf[:n-1], n-1) {
		n--
	}
	return string(buf[:n])
}

// fts5PorterIsVowel implements the FTS5 porter vowel test: y counts as a
// vowel only when bYIsVowel is set (the preceding character is a
// consonant).
func fts5PorterIsVowel(c byte, bYIsVowel bool) bool {
	return c == 'a' || c == 'e' || c == 'i' || c == 'o' || c == 'u' || (bYIsVowel && c == 'y')
}

// fts5PorterGobbleVC scans a stem for one vowel-consonant pair, tracking
// the consonant state for the y rule. Returns the index just past the
// consonant, or 0 when no VC pair exists.
func fts5PorterGobbleVC(z []byte, bPrevCons bool) int {
	bCons := bPrevCons
	i := 0
	for ; i < len(z); i++ {
		bCons = !fts5PorterIsVowel(z[i], bCons)
		if !bCons {
			break
		}
	}
	for i++; i < len(z); i++ {
		bCons = !fts5PorterIsVowel(z[i], bCons)
		if bCons {
			return i + 1
		}
	}
	return 0
}

// porter rule condition: (m > 0)
func fts5Porter_MGt0(z []byte, n int) bool {
	return fts5PorterGobbleVC(z[:n], false) != 0
}

// porter rule condition: (m > 1)
func fts5Porter_MGt1(z []byte, n int) bool {
	m := fts5PorterGobbleVC(z[:n], false)
	return m != 0 && fts5PorterGobbleVC(z[m:n], true) != 0
}

// porter rule condition: (m = 1)
func fts5Porter_MEq1(z []byte, n int) bool {
	m := fts5PorterGobbleVC(z[:n], false)
	return m != 0 && fts5PorterGobbleVC(z[m:n], true) == 0
}

// porter rule condition: (*o) — ends in consonant-vowel-consonant with a
// final consonant other than w, x or y.
func fts5Porter_Ostar(z []byte, n int) bool {
	if n < 3 || z[n-1] == 'w' || z[n-1] == 'x' || z[n-1] == 'y' {
		return false
	}
	mask := 0
	bCons := false
	for i := 0; i < n; i++ {
		bCons = !fts5PorterIsVowel(z[i], bCons)
		mask = (mask << 1)
		if bCons {
			mask++
		}
	}
	return mask&0x0007 == 0x0005
}

// porter rule condition: (m > 1 and (*S or *T))
func fts5Porter_MGt1_and_S_or_T(z []byte, n int) bool {
	return n > 0 && (z[n-1] == 's' || z[n-1] == 't') && fts5Porter_MGt1(z, n)
}

// porter rule condition: (*v*)
func fts5Porter_Vowel(z []byte, n int) bool {
	for i := 0; i < n; i++ {
		if fts5PorterIsVowel(z[i], i > 0) {
			return true
		}
	}
	return false
}

// fts5PorterStep1B: (m>0) EED -> EE; (*v*) ED -> ""; (*v*) ING -> "".
// Returns true when a substitution removed a suffix (step 1b2 follows).
func fts5PorterStep1B(buf []byte, pn *int) bool {
	n := *pn
	if n < 2 {
		return false
	}
	switch buf[n-2] {
	case 'e':
		if n > 3 && string(buf[n-3:n]) == "eed" {
			if fts5Porter_MGt0(buf, n-3) {
				copy(buf[n-3:n-1], "ee")
				*pn = n - 1
			}
		} else if n > 2 && string(buf[n-2:n]) == "ed" {
			if fts5Porter_Vowel(buf, n-2) {
				*pn = n - 2
				return true
			}
		}
	case 'n':
		if n > 3 && string(buf[n-3:n]) == "ing" {
			if fts5Porter_Vowel(buf, n-3) {
				*pn = n - 3
				return true
			}
		}
	}
	return false
}

// fts5PorterStep1B2: AT -> ATE, BL -> BLE, IZ -> IZE.
func fts5PorterStep1B2(buf []byte, pn *int) bool {
	n := *pn
	if n < 2 {
		return false
	}
	switch buf[n-2] {
	case 'a':
		if n > 2 && string(buf[n-2:n]) == "at" {
			copy(buf[n-2:n+1], "ate")
			*pn = n + 1
			return true
		}
	case 'b':
		if n > 2 && string(buf[n-2:n]) == "bl" {
			copy(buf[n-2:n+1], "ble")
			*pn = n + 1
			return true
		}
	case 'i':
		if n > 2 && string(buf[n-2:n]) == "iz" {
			copy(buf[n-2:n+1], "ize")
			*pn = n + 1
			return true
		}
	}
	return false
}

// fts5PorterStep2 replaces step-2 suffixes when (m > 0).
func fts5PorterStep2(buf []byte, pn *int) {
	n := *pn
	if n < 2 {
		return
	}
	switch buf[n-2] {
	case 'a':
		if n > 7 && string(buf[n-7:n]) == "ational" {
			if fts5Porter_MGt0(buf, n-7) {
				copy(buf[n-7:n-4], "ate")
				*pn = n - 4
			}
		} else if n > 6 && string(buf[n-6:n]) == "tional" {
			if fts5Porter_MGt0(buf, n-6) {
				copy(buf[n-6:n-2], "tion")
				*pn = n - 2
			}
		}
	case 'c':
		if n > 4 && string(buf[n-4:n]) == "enci" {
			if fts5Porter_MGt0(buf, n-4) {
				copy(buf[n-4:n], "ence")
			}
		} else if n > 4 && string(buf[n-4:n]) == "anci" {
			if fts5Porter_MGt0(buf, n-4) {
				copy(buf[n-4:n], "ance")
			}
		}
	case 'e':
		if n > 4 && string(buf[n-4:n]) == "izer" {
			if fts5Porter_MGt0(buf, n-4) {
				copy(buf[n-4:n-1], "ize")
				*pn = n - 1
			}
		}
	case 'g':
		if n > 4 && string(buf[n-4:n]) == "logi" {
			if fts5Porter_MGt0(buf, n-4) {
				copy(buf[n-4:n-1], "log")
				*pn = n - 1
			}
		}
	case 'l':
		if n > 3 && string(buf[n-3:n]) == "bli" {
			if fts5Porter_MGt0(buf, n-3) {
				copy(buf[n-3:n], "ble")
			}
		} else if n > 4 && string(buf[n-4:n]) == "alli" {
			if fts5Porter_MGt0(buf, n-4) {
				copy(buf[n-4:n-2], "al")
				*pn = n - 2
			}
		} else if n > 5 && string(buf[n-5:n]) == "entli" {
			if fts5Porter_MGt0(buf, n-5) {
				copy(buf[n-5:n-2], "ent")
				*pn = n - 2
			}
		} else if n > 3 && string(buf[n-3:n]) == "eli" {
			if fts5Porter_MGt0(buf, n-3) {
				copy(buf[n-3:n-2], "e")
				*pn = n - 2
			}
		} else if n > 5 && string(buf[n-5:n]) == "ousli" {
			if fts5Porter_MGt0(buf, n-5) {
				copy(buf[n-5:n-2], "ous")
				*pn = n - 2
			}
		}
	case 'o':
		if n > 7 && string(buf[n-7:n]) == "ization" {
			if fts5Porter_MGt0(buf, n-7) {
				copy(buf[n-7:n-4], "ize")
				*pn = n - 4
			}
		} else if n > 5 && string(buf[n-5:n]) == "ation" {
			if fts5Porter_MGt0(buf, n-5) {
				copy(buf[n-5:n-2], "ate")
				*pn = n - 2
			}
		} else if n > 4 && string(buf[n-4:n]) == "ator" {
			if fts5Porter_MGt0(buf, n-4) {
				copy(buf[n-4:n-1], "ate")
				*pn = n - 1
			}
		}
	case 's':
		if n > 5 && string(buf[n-5:n]) == "alism" {
			if fts5Porter_MGt0(buf, n-5) {
				copy(buf[n-5:n-3], "al")
				*pn = n - 3
			}
		} else if n > 7 && string(buf[n-7:n]) == "iveness" {
			if fts5Porter_MGt0(buf, n-7) {
				copy(buf[n-7:n-4], "ive")
				*pn = n - 4
			}
		} else if n > 7 && string(buf[n-7:n]) == "fulness" {
			if fts5Porter_MGt0(buf, n-7) {
				copy(buf[n-7:n-4], "ful")
				*pn = n - 4
			}
		} else if n > 7 && string(buf[n-7:n]) == "ousness" {
			if fts5Porter_MGt0(buf, n-7) {
				copy(buf[n-7:n-4], "ous")
				*pn = n - 4
			}
		}
	case 't':
		if n > 5 && string(buf[n-5:n]) == "aliti" {
			if fts5Porter_MGt0(buf, n-5) {
				copy(buf[n-5:n-3], "al")
				*pn = n - 3
			}
		} else if n > 5 && string(buf[n-5:n]) == "iviti" {
			if fts5Porter_MGt0(buf, n-5) {
				copy(buf[n-5:n-2], "ive")
				*pn = n - 2
			}
		} else if n > 6 && string(buf[n-6:n]) == "biliti" {
			if fts5Porter_MGt0(buf, n-6) {
				copy(buf[n-6:n-3], "ble")
				*pn = n - 3
			}
		}
	}
}

// fts5PorterStep3 replaces step-3 suffixes when (m > 0).
func fts5PorterStep3(buf []byte, pn *int) {
	n := *pn
	if n < 2 {
		return
	}
	switch buf[n-2] {
	case 'a':
		if n > 4 && string(buf[n-4:n]) == "ical" {
			if fts5Porter_MGt0(buf, n-4) {
				copy(buf[n-4:n-2], "ic")
				*pn = n - 2
			}
		}
	case 's':
		if n > 4 && string(buf[n-4:n]) == "ness" {
			if fts5Porter_MGt0(buf, n-4) {
				*pn = n - 4
			}
		}
	case 't':
		if n > 5 && string(buf[n-5:n]) == "icate" {
			if fts5Porter_MGt0(buf, n-5) {
				copy(buf[n-5:n-3], "ic")
				*pn = n - 3
			}
		} else if n > 5 && string(buf[n-5:n]) == "iciti" {
			if fts5Porter_MGt0(buf, n-5) {
				copy(buf[n-5:n-3], "ic")
				*pn = n - 3
			}
		}
	case 'u':
		if n > 3 && string(buf[n-3:n]) == "ful" {
			if fts5Porter_MGt0(buf, n-3) {
				*pn = n - 3
			}
		}
	case 'v':
		if n > 5 && string(buf[n-5:n]) == "ative" {
			if fts5Porter_MGt0(buf, n-5) {
				*pn = n - 5
			}
		}
	case 'z':
		if n > 5 && string(buf[n-5:n]) == "alize" {
			if fts5Porter_MGt0(buf, n-5) {
				copy(buf[n-5:n-3], "al")
				*pn = n - 3
			}
		}
	}
}

// fts5PorterStep4 removes step-4 suffixes when (m > 1).
func fts5PorterStep4(buf []byte, pn *int) {
	n := *pn
	if n < 2 {
		return
	}
	switch buf[n-2] {
	case 'a':
		if n > 2 && string(buf[n-2:n]) == "al" {
			if fts5Porter_MGt1(buf, n-2) {
				*pn = n - 2
			}
		}
	case 'c':
		if n > 4 && string(buf[n-4:n]) == "ance" {
			if fts5Porter_MGt1(buf, n-4) {
				*pn = n - 4
			}
		} else if n > 4 && string(buf[n-4:n]) == "ence" {
			if fts5Porter_MGt1(buf, n-4) {
				*pn = n - 4
			}
		}
	case 'e':
		if n > 2 && string(buf[n-2:n]) == "er" {
			if fts5Porter_MGt1(buf, n-2) {
				*pn = n - 2
			}
		}
	case 'i':
		if n > 2 && string(buf[n-2:n]) == "ic" {
			if fts5Porter_MGt1(buf, n-2) {
				*pn = n - 2
			}
		}
	case 'l':
		if n > 4 && string(buf[n-4:n]) == "able" {
			if fts5Porter_MGt1(buf, n-4) {
				*pn = n - 4
			}
		} else if n > 4 && string(buf[n-4:n]) == "ible" {
			if fts5Porter_MGt1(buf, n-4) {
				*pn = n - 4
			}
		}
	case 'n':
		if n > 3 && string(buf[n-3:n]) == "ant" {
			if fts5Porter_MGt1(buf, n-3) {
				*pn = n - 3
			}
		} else if n > 5 && string(buf[n-5:n]) == "ement" {
			if fts5Porter_MGt1(buf, n-5) {
				*pn = n - 5
			}
		} else if n > 4 && string(buf[n-4:n]) == "ment" {
			if fts5Porter_MGt1(buf, n-4) {
				*pn = n - 4
			}
		} else if n > 3 && string(buf[n-3:n]) == "ent" {
			if fts5Porter_MGt1(buf, n-3) {
				*pn = n - 3
			}
		}
	case 'o':
		if n > 3 && string(buf[n-3:n]) == "ion" {
			if fts5Porter_MGt1_and_S_or_T(buf, n-3) {
				*pn = n - 3
			}
		} else if n > 2 && string(buf[n-2:n]) == "ou" {
			if fts5Porter_MGt1(buf, n-2) {
				*pn = n - 2
			}
		}
	case 's':
		if n > 3 && string(buf[n-3:n]) == "ism" {
			if fts5Porter_MGt1(buf, n-3) {
				*pn = n - 3
			}
		}
	case 't':
		if n > 3 && string(buf[n-3:n]) == "ate" {
			if fts5Porter_MGt1(buf, n-3) {
				*pn = n - 3
			}
		} else if n > 3 && string(buf[n-3:n]) == "iti" {
			if fts5Porter_MGt1(buf, n-3) {
				*pn = n - 3
			}
		}
	case 'u':
		if n > 3 && string(buf[n-3:n]) == "ous" {
			if fts5Porter_MGt1(buf, n-3) {
				*pn = n - 3
			}
		}
	case 'v':
		if n > 3 && string(buf[n-3:n]) == "ive" {
			if fts5Porter_MGt1(buf, n-3) {
				*pn = n - 3
			}
		}
	case 'z':
		if n > 3 && string(buf[n-3:n]) == "ize" {
			if fts5Porter_MGt1(buf, n-3) {
				*pn = n - 3
			}
		}
	}
}
