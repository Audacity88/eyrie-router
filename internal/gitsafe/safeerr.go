package gitsafe

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode"
)

// Sanitized errors for the exec sandbox (internal/embedded exec code) and
// this package. Every such error is logged by AgentLoop and returned to the
// model, so its text must never carry anything a secret could be in: a git
// config value or anything derived from one, file contents, an environment
// value, a symlink target, a path resolved through config, metadata or a
// symlink, or the text of an OS error (which repeats the path it failed
// on). See internal/embedded/exec_errors.go for the full policy.
//
// The rule is enforced by construction: Errorf, Causef and Wrapf take a
// format and Arg values only, and Arg has an unexported method, so only
// the types below can be shown: a Label (fixed text), a Count, or a
// WorkspacePath (a path inside the workspace, relative to it). An OS error
// is kept only as its errno class (Class). errlint_test.go in both
// packages fails the build's tests on fmt.Errorf, errors.New, errors.Join,
// "%w", "%v", a dynamic Label conversion or a raw .Error() call outside
// the constructor files.

// Arg is a value a sanitized error may show.
type Arg interface{ safeArg() string }

// Label is fixed descriptive text: a constant, a git config key name
// (embedded's gitConfigEntry.safeName), or a label built from those with
// Labelf. Never data read from a file, a config value, an environment value
// or a resolved path.
type Label string

func (l Label) safeArg() string { return string(l) }

// Labelf builds a Label from other safe values.
func Labelf(format string, args ...Arg) Label { return Label(render(format, args)) }

// Count is a number (a limit, a link count, a PATH entry's position).
type Count int

func (n Count) safeArg() string { return strconv.Itoa(int(n)) }

// WorkspacePath is a path shown relative to the workspace root, or as "a
// path outside the workspace" when it is not lexically under the root.
// Paths spelled under the root are the ones the command can list anyway.
type WorkspacePath struct{ text string }

func (w WorkspacePath) safeArg() string { return w.text }

// InWorkspace returns p relative to root (root itself is "the workspace
// root"); anything else, however it is spelled, is "a path outside the
// workspace". Control characters and invalid UTF-8 are escaped.
func InWorkspace(root, p string) WorkspacePath {
	root = strings.TrimRight(root, "/")
	switch {
	case root == "" || p == "":
		return WorkspacePath{"a path outside the workspace"}
	case p == root:
		return WorkspacePath{"the workspace root"}
	case strings.HasPrefix(p, root+"/"):
		rel := filepath.ToSlash(strings.TrimPrefix(p, root+"/"))
		if strings.Contains("/"+rel+"/", "/../") {
			return WorkspacePath{"a path outside the workspace"}
		}
		return WorkspacePath{"workspace path " + strconv.Quote(escape(rel))}
	}
	return WorkspacePath{"a path outside the workspace"}
}

// RelName is a path inside the workspace shown bare, relative to the
// root ("." for the root itself), for lists of what Eyrie changed there;
// anything not lexically under the root is "a path outside the workspace".
type RelName struct{ text string }

func (w RelName) safeArg() string { return w.text }

// InWorkspaceRel is RelName for p.
func InWorkspaceRel(root, p string) RelName {
	root = strings.TrimRight(root, "/")
	switch {
	case root == "" || p == "":
	case p == root:
		return RelName{"."}
	case strings.HasPrefix(p, root+"/"):
		rel := filepath.ToSlash(strings.TrimPrefix(p, root+"/"))
		if !strings.Contains("/"+rel+"/", "/../") {
			return RelName{escape(rel)}
		}
	}
	return RelName{"a path outside the workspace"}
}

// Mode is a file mode shown in octal.
type Mode uint32

func (m Mode) safeArg() string { return fmt.Sprintf("%04o", uint32(m)) }

// WorkspaceRoot names the workspace root itself, which the user chose and
// the model was given; it is shown only where the user needs it (the
// exec-taint clear command).
type WorkspaceRoot string

func (w WorkspaceRoot) safeArg() string { return strconv.Quote(escape(string(w))) }

func escape(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	var b strings.Builder
	for _, r := range s {
		if unicode.IsControl(r) {
			fmt.Fprintf(&b, "\\u%04x", r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Error is the one sanitized error type. Its text is built only from a
// format and Arg values; cause, when set, is another *Error or an error
// class from Class, so no unsanitized text is reachable through it either.
type Error struct {
	msg   string
	cause error
}

func (e *Error) Error() string { return e.msg }

func (e *Error) Unwrap() error { return e.cause }

func render(format string, args []Arg) string {
	vals := make([]any, len(args))
	for i, a := range args {
		if a == nil {
			vals[i] = "?"
			continue
		}
		if n, ok := a.(Count); ok {
			vals[i] = int(n) // for %d
			continue
		}
		vals[i] = a.safeArg()
	}
	return fmt.Sprintf(format, vals...)
}

// Errorf builds a sanitized error with no cause.
func Errorf(format string, args ...Arg) error {
	return &Error{msg: render(format, args)}
}

// Causef builds a sanitized error caused by err, which is reduced to its
// class (Class): the message ends with ": " and the class's fixed text.
func Causef(err error, format string, args ...Arg) error {
	c := Class(err)
	msg := render(format, args)
	if c != nil {
		msg += ": " + c.Error()
	}
	return &Error{msg: msg, cause: c}
}

// Wrapf adds context after a sanitized error's text (Sanitize is applied to
// err first): the text is err's text followed by the formatted suffix.
func Wrapf(err error, format string, args ...Arg) error {
	s := Sanitize(err)
	if s == nil {
		return Errorf(format, args...)
	}
	return &Error{msg: s.Error() + render(format, args), cause: s}
}

// Sanitize returns err when it is already sanitized, and otherwise an
// error showing only its class. Every boundary where an error leaves the
// exec sandbox applies it, so an error built some other way cannot leak.
func Sanitize(err error) error {
	if err == nil {
		return nil
	}
	switch err.(type) {
	case *Error, *TaintedError:
		return err
	}
	c := Class(err)
	return &Error{msg: "exec refused: " + c.Error(), cause: c}
}

// Reason is err's text after Class, as a Label: a sanitized error's own
// text, or its class ("permission denied").
func Reason(err error) Label {
	if c := Class(err); c != nil {
		return Label(c.Error()) // safe-label: Class returns only sanitized or fixed text
	}
	return ""
}

// SafeText is the text of err after Sanitize: the only way code under the
// sanitized-error rule reads an error's text.
func SafeText(err error) string {
	if err == nil {
		return ""
	}
	return Sanitize(err).Error()
}

// errClass is an error's class: a fixed text, and for errors.Is the errno
// or sentinel it came from.
type errClass struct {
	text string
	is   error
}

func (c *errClass) Error() string { return c.text }

func (c *errClass) Unwrap() error { return c.is }

// Class reduces err to its class: a sanitized *Error stays as it is; an
// errno (from any *PathError, *LinkError, *SyscallError) becomes its fixed
// text ("permission denied"); context cancellation and the io/fs sentinels
// keep their fixed text; anything else is "an unexpected error". The
// result never holds the original text.
func Class(err error) error {
	if err == nil {
		return nil
	}
	var s *Error
	if errors.As(err, &s) {
		return s
	}
	var te *TaintedError
	if errors.As(err, &te) {
		return te
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return &errClass{text: errno.Error(), is: errno}
	}
	for _, sentinel := range []error{context.Canceled, context.DeadlineExceeded, fs.ErrNotExist, fs.ErrPermission, fs.ErrExist, fs.ErrInvalid, fs.ErrClosed} {
		if errors.Is(err, sentinel) {
			return &errClass{text: sentinel.Error(), is: sentinel}
		}
	}
	return &errClass{text: "an unexpected error"}
}
