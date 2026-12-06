package languages

// maskMarkdownCodeSpans replaces code-span contents and delimiters with spaces
// while preserving byte length and line breaks, so link extraction ignores
// examples without changing source positions.
func maskMarkdownCodeSpans(text string) string {
	masked := []byte(text)
	for i := 0; i < len(text); {
		if text[i] != '`' {
			i++
			continue
		}

		opener := i
		openerLen := 1
		for i+openerLen < len(text) && text[i+openerLen] == '`' {
			openerLen++
		}
		i += openerLen

		closer := -1
		for i < len(text) {
			if text[i] != '`' {
				i++
				continue
			}
			runStart := i
			runLen := 1
			for i+runLen < len(text) && text[i+runLen] == '`' {
				runLen++
			}
			if runLen == openerLen {
				closer = runStart
				i = runStart + runLen
				break
			}
			i = runStart + runLen
		}
		if closer < 0 {
			i = opener + openerLen
			continue
		}

		end := closer + openerLen
		for j := opener; j < end; j++ {
			if masked[j] != '\n' && masked[j] != '\r' {
				masked[j] = ' '
			}
		}
	}
	return string(masked)
}
