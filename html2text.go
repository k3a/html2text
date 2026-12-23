package html2text

import (
	"bytes"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Line break constants
// Deprecated: Please use HTML2TextWithOptions(text, WithUnixLineBreak())
const (
	WIN_LBR  = "\r\n"
	UNIX_LBR = "\n"
)

var (
	legacyLBR             = WIN_LBR
	badTagnamesRE         = regexp.MustCompile(`^(head|script|style)$`)
	hrefAttrRE            = regexp.MustCompile(`(?i)[ \t\n\r\f]href\s*=\s*('([^']*?)'|"([^"]*?)"|([^\s"'` + "`" + `=<>]+))`)
	entityRE              = regexp.MustCompile(`(?i)^(#(?:x[a-f0-9]+|[0-9]+)|[a-zA-Z]{1,32});?`)
	headersRE             = regexp.MustCompile(`^(\/)?h[1-6]$`)
	numericEntityRE       = regexp.MustCompile(`(?i)^#(x?[a-f0-9]+)`)
	defaultAllowedSchemes = []string{"http", "https", "mailto", "tel", "sms"}
)

type options struct {
	lbr            string
	linksInnerText bool
	listPrefix     string
	keepSpaces     bool
	allowedSchemes []string
}

func newOptions() *options {
	// apply defaults
	return &options{
		lbr:        WIN_LBR,
		keepSpaces: false,
	}
}

// Option is a functional option
type Option func(*options)

// WithUnixLineBreaks instructs the converter to use unix line breaks ("\n" instead of "\r\n" default)
func WithUnixLineBreaks() Option {
	return func(o *options) {
		o.lbr = UNIX_LBR
	}
}

// WithLinksInnerText instructs the converter to retain link tag inner text and append href URLs in angle brackets after the text
// Example: click news <http://bit.ly/2n4wXRs>
func WithLinksInnerText() Option {
	return func(o *options) {
		o.linksInnerText = true
	}
}

// WithListSupportPrefix formats <ul> and <li> lists with the specified prefix
func WithListSupportPrefix(prefix string) Option {
	return func(o *options) {
		o.listPrefix = prefix
	}
}

// WithListSupport formats <ul> and <li> lists with " - " prefix
func WithListSupport() Option {
	return WithListSupportPrefix(" - ")
}

// WithKeepSpaces keep spaces as they are
func WithKeepSpaces() Option {
	return func(o *options) {
		o.keepSpaces = true
	}
}

// WithAllowedURLSchemes restricts valid URL schemes (example: []string{"http", "https", "mailto"}).
// URLs with invalid schemes are ignored.
// If this option is not used, default allowed schemes are http, https, mailto, tel and sms.
func WithAllowedURLSchemes(s []string) Option {
	return func(o *options) {
		o.allowedSchemes = s
	}
}

func parseHTMLEntity(entName string) (string, bool) {
	if r, ok := entity[entName]; ok {
		return string(r), true
	}

	if match := numericEntityRE.FindStringSubmatch(entName); len(match) == 2 {
		var (
			err    error
			n      int64
			digits = match[1]
		)

		base := 10
		if digits != "" && (digits[0] == 'x' || digits[0] == 'X') {
			base = 16
			digits = digits[1:]
		}

		n, err = strconv.ParseInt(digits, base, 64)
		if err == nil {
			// ignore null char, legacy override, out of range or lone surrogates
			if n == 0 || (n >= 0x80 && n <= 0x9F) || n > utf8.MaxRune || (n >= 0xD800 && n <= 0xDFFF) {
				return "", true
			}

			return string(rune(n)), true
		}
	}

	return "", false
}

// startsMarkup reports whether the '<' at html[i] begins markup (a tag,
// comment or declaration). As in HTML parsing, a '<' not followed by an ASCII
// letter, '/', '!' or '?' is plain text (for example "a < b").
func startsMarkup(html string, i int) bool {
	if i+1 >= len(html) {
		return false
	}
	c := html[i+1]
	return c == '/' || c == '!' || c == '?' || (c|0x20 >= 'a' && c|0x20 <= 'z')
}

func parseTagName(s string) string {
	for i, r := range s {
		switch r {
		case ' ', '\t', '\n', '\r', '\f':
			return s[:i]
		}
		if i > 0 && r == '/' { // tags like <br/>
			return s[:i]
		}
	}
	return s
}

// isSelfClosing reports whether tag, the text between '<' and '>', is written
// as an XHTML empty element. A '/' that ends an unquoted value does not count.
func isSelfClosing(tag, name string) bool {
	if !strings.HasSuffix(tag, "/") {
		return false
	}
	rest := tag[:len(tag)-1]
	last := rest[len(rest)-1]
	return last == '"' || last == '\'' || isHTMLWhitespace(rune(last)) || strings.EqualFold(rest, name)
}

// closingTagIndex returns the index in html, at or after from, of the closing
// tag of the element name, or len(html) if there is none. It is used for
// <script> and <style>, whose content is not markup.
// The "script data double escaped" state (<!--<script> inside a script) is not
// tracked.
func closingTagIndex(html string, from int, name string) int {
	for {
		i := strings.Index(html[from:], "</")
		if i < 0 {
			return len(html)
		}
		i += from
		from = i + 2

		end := from + len(name)
		if end < len(html) && strings.EqualFold(html[from:end], name) {
			if c := html[end]; c == '>' || c == '/' || isHTMLWhitespace(rune(c)) {
				return i
			}
		}
	}
}

// openLink is an <a> tag waiting for its </a>.
type openLink struct {
	href string // sanitized, "" if missing or not allowed
	// output state at the <a> tag, restored when the href replaces the link text
	outLen          int
	canPrintNewline bool
}

// SetUnixLbr with argument true sets Unix-style line-breaks in output ("\n")
// with argument false sets Windows-style line-breaks in output ("\r\n", the default)
// Deprecated: Please use HTML2TextWithOptions(text, WithUnixLineBreak())
func SetUnixLbr(b bool) {
	if b {
		legacyLBR = UNIX_LBR
	} else {
		legacyLBR = WIN_LBR
	}
}

func htmlEntitiesToText(htmlEntsText string, hrefContext bool) string {
	outBuf := bytes.NewBufferString("")
	entSkip := 0

	for i, r := range htmlEntsText {
		if entSkip > 0 {
			entSkip -= len(string(r))
			continue
		}

		if r == '&' { //possible html entity
			m := entityRE.FindStringSubmatch(htmlEntsText[i+1:])

			if len(m) == 2 {
				entName := m[1]

				if ent, isEnt := parseHTMLEntity(entName); isEnt {
					for _, er := range ent {
						if !hrefContext && isCollapsibleWhitespace(er) {
							outBuf.WriteString(" ")
						} else {
							outBuf.WriteRune(er)
						}
					}
					entSkip = len(m[0])
					continue
				}
			}
		}

		if !hrefContext && isCollapsibleWhitespace(r) {
			writeSpace(outBuf)
		} else {
			outBuf.WriteRune(r)
		}
	}

	return outBuf.String()
}

// HTMLEntitiesToText decodes HTML entities inside a provided
// string and returns decoded text
func HTMLEntitiesToText(htmlEntsText string) string {
	return htmlEntitiesToText(htmlEntsText, false)
}

func writeSpace(outBuf *bytes.Buffer) {
	bts := outBuf.Bytes()
	if len(bts) > 0 && bts[len(bts)-1] != ' ' {
		outBuf.WriteString(" ")
	}
}

// isIgnoredChar returns true for control characters (except for HTML whitespace) and Unicode soft hyphen.
func isIgnoredChar(r rune) bool {
	if isHTMLWhitespace(r) {
		return false
	}
	return unicode.IsControl(r) || r == 0xad
}

// isSpace returns true for runes which should be treated as space characters.
func isSpace(r rune) bool {
	switch {
	case r == ' ', r >= 0x2008 && r <= 0x200B:
		return true
	}
	return false
}

// isHTMLWhitespace returns true for runes representing a collabsible HTML whitespace.
func isHTMLWhitespace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\r', '\f':
		return true
	}
	return false
}

// isCollapsibleWhitespace returns true if the rune is a HTML whitespace or a Unicode line or paragraph separator.
func isCollapsibleWhitespace(r rune) bool {
	return isHTMLWhitespace(r) || r == 0x2028 || r == 0x2029
}

// isZeroWidth returns true for zero-width spaces and invisible format characters.
func isZeroWidth(r rune) bool {
	switch r {
	case '\u200B', '\u200C', '\u200D', '\u2060', '\uFEFF':
		return true
	default:
		return unicode.Is(unicode.Cf, r)
	}
}

func parseAndSanitizeHref(link string) string {
	decoded := strings.TrimSpace(htmlEntitiesToText(link, true))
	return strings.Map(func(r rune) rune {
		switch {
		case r == ' ':
			return r
		case r == '\\':
			return '/'
		case unicode.IsSpace(r) || isIgnoredChar(r) || isZeroWidth(r):
			return -1
		default:
			return r
		}

	}, decoded)
}

// isBadHref checks whether a link href is a valid and allowed URL.
func isBadHref(link string, allowedSchemes []string) bool {
	u, err := url.Parse(link)
	if err != nil {
		return true
	}

	if u.Scheme == "" {
		return false
	}

	if allowedSchemes == nil {
		allowedSchemes = defaultAllowedSchemes
	}

	for _, sch := range allowedSchemes {
		if strings.EqualFold(u.Scheme, strings.TrimSuffix(sch, ":")) {
			return false
		}
	}

	return true
}

// HTML2Text converts html into a text form.
// The output is plain text, do not embed the result back into HTML without escaping.
func HTML2Text(html string) string {
	var opts []Option
	if legacyLBR == UNIX_LBR {
		opts = append(opts, WithUnixLineBreaks())
	}
	return HTML2TextWithOptions(html, opts...)
}

// HTML2TextWithOptions converts html into a text form with additional options.
// The output is plain text, do not embed the result back into HTML without escaping.
func HTML2TextWithOptions(html string, reqOpts ...Option) string {
	opts := newOptions()
	for _, opt := range reqOpts {
		opt(opts)
	}

	inLen := len(html)
	tagStart := 0
	var badTagStack []string // stack of open tag names for <head>, <script>, <style>
	shouldOutput := true
	var links []openLink    // stack of open <a> tags
	tagQuoteChar := rune(0) // tracks quote context inside tags (0 = no quote, '"' or '\'' when inside quoted attr value)
	// new line cannot be printed at the beginning or
	// for <p> after a new line created by previous <p></p>
	canPrintNewline := false
	skipUntil := -1 // byte index until which to skip content (used for HTML comments)

	outBuf := bytes.NewBufferString("")

	for i, r := range html {
		if skipUntil >= 0 && i < skipUntil {
			continue
		}
		skipUntil = -1

		if inLen > 0 && i == inLen-1 {
			// prevent new line at the end of the document
			canPrintNewline = false
		}

		switch {
		case isIgnoredChar(r):
			continue

		// new lines and spaces adding a single space if not there yet
		case isCollapsibleWhitespace(r):
			if shouldOutput && len(badTagStack) == 0 {
				if !isSpace(r) || !opts.keepSpaces {
					writeSpace(outBuf)
					continue
				}
			}

		case r == '&' && shouldOutput && len(badTagStack) == 0: // possible html entity
			m := entityRE.FindStringSubmatch(html[i+1:])

			if len(m) == 2 {
				entName := m[1]

				if ent, isEnt := parseHTMLEntity(entName); isEnt {
					for _, er := range ent {
						if isIgnoredChar(er) {
						} else if isCollapsibleWhitespace(er) {
							writeSpace(outBuf)
						} else {
							outBuf.WriteRune(er)
						}
					}
					skipUntil = i + len(m[0]) + 1
					continue
				}
			}

		case r == '"': // double-quote in attribute
			if !shouldOutput {
				switch tagQuoteChar {
				case '"':
					tagQuoteChar = 0
				case 0:
					tagQuoteChar = '"'
				}
			}

		case r == '\'': // single-quote in attribute
			if !shouldOutput {
				switch tagQuoteChar {
				case '\'':
					tagQuoteChar = 0
				case 0:
					tagQuoteChar = '\''
				}
			}

		case r == '<' && (!shouldOutput || startsMarkup(html, i)): // start of a tag
			if tagQuoteChar != 0 {
				continue // inside attribute quotes, not a real tag start
			}
			// Check for HTML comments <!-- ... -->
			if i+3 < inLen && html[i:i+4] == "<!--" {
				closeIdx := strings.Index(html[i+4:], "-->")
				if closeIdx >= 0 {
					// Skip over the entire comment including -->
					skipUntil = i + 4 + closeIdx + 3
				} else {
					// No closing --> found; skip rest of input
					skipUntil = inLen
				}
				continue
			}
			tagStart = i + 1
			shouldOutput = false
			continue

		case r == '>' && !shouldOutput: // end of a tag
			if tagQuoteChar != 0 {
				continue // inside attribute quotes, not a real tag end
			}
			shouldOutput = true
			tag := html[tagStart:i]
			tagContentLowercase := strings.ToLower(tag)
			tagNameLowercase := parseTagName(tagContentLowercase)

			if (tagNameLowercase == "/ul" || tagNameLowercase == "/ol") && len(badTagStack) == 0 {
				outBuf.WriteString(opts.lbr)
			} else if (tagNameLowercase == "li" || tagNameLowercase == "li/") && len(badTagStack) == 0 {
				if opts.listPrefix != "" {
					outBuf.WriteString(opts.lbr)
					outBuf.WriteString(opts.listPrefix)
				} else {
					outBuf.WriteString(opts.lbr)
				}
			} else if headersRE.MatchString(tagNameLowercase) && len(badTagStack) == 0 {
				if canPrintNewline {
					outBuf.WriteString(opts.lbr)
					outBuf.WriteString(opts.lbr)
				}
				canPrintNewline = false
			} else if (tagNameLowercase == "br" || tagNameLowercase == "br/") && len(badTagStack) == 0 {
				// new line
				outBuf.WriteString(opts.lbr)
			} else if (tagNameLowercase == "p" || tagNameLowercase == "/p") && len(badTagStack) == 0 {
				if canPrintNewline {
					outBuf.WriteString(opts.lbr)
					outBuf.WriteString(opts.lbr)
				}
				canPrintNewline = false
			} else if tagNameLowercase == "/a" {
				// end of link
				// links can be empty can happen if isBadHref matches the link
				if len(links) > 0 {
					link := links[len(links)-1]
					links = links[:len(links)-1]

					if !opts.linksInnerText {
						// the href replaces the link text. This is done only now, so
						// that an <a> which is never closed keeps the text after it
						outBuf.Truncate(link.outLen)
						canPrintNewline = link.canPrintNewline
					}

					if link.href != "" && len(badTagStack) == 0 {
						if opts.linksInnerText {
							outBuf.WriteString(" <")
							outBuf.WriteString(link.href)
							outBuf.WriteString(">")
						} else {
							outBuf.WriteString(link.href)
						}
					}
				}
			} else if tagNameLowercase == "a" {
				// start of link
				href := ""

				// parse link href
				m := hrefAttrRE.FindStringSubmatch(tag)
				if len(m) == 5 {
					link := m[2]
					if len(link) == 0 {
						link = m[3]
						if len(link) == 0 {
							link = m[4]
						}
					}

					link = parseAndSanitizeHref(link)

					if !isBadHref(link, opts.allowedSchemes) {
						href = link
					}
				} else if isSelfClosing(tag, "a") {
					continue // an empty anchor such as <a name="top"/>
				}

				links = append(links, openLink{href, outBuf.Len(), canPrintNewline})
			} else if badTagnamesRE.MatchString(tagNameLowercase) {
				if isSelfClosing(tag, tagNameLowercase) {
					continue // an empty element such as <script src="x"/>
				}
				// unwanted block
				badTagStack = append(badTagStack, tagNameLowercase)
				if tagNameLowercase != "head" {
					// a '<' or a quote in the content must not hide the closing tag
					skipUntil = closingTagIndex(html, i+1, tagNameLowercase)
				}
			} else if len(tagNameLowercase) > 0 && tagNameLowercase[0] == '/' &&
				badTagnamesRE.MatchString(tagNameLowercase[1:]) {
				// end of unwanted block - only pop if matching tag is on top
				openingTag := tagNameLowercase[1:]
				if len(badTagStack) > 0 && badTagStack[len(badTagStack)-1] == openingTag {
					badTagStack = badTagStack[:len(badTagStack)-1]
				}
			}
			continue

		} // switch end

		if shouldOutput && len(badTagStack) == 0 {
			canPrintNewline = true
			outBuf.WriteRune(r)
		}
	}

	return outBuf.String()
}
