package workspace

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// OptionalManualCheckpoint is an opaque local proof. It contains only a
// version, byte count, and digests; never a reflog actor, timestamp or message.
type OptionalManualCheckpoint string

const manualLogLimit = 8 << 20

type manualFence struct {
	size       int
	id, digest string
}

func (c OptionalManualCheckpoint) Valid() bool { _, ok := c.parse(); return ok }

func (c OptionalManualCheckpoint) parse() (manualFence, bool) {
	if len(c) > 160 {
		return manualFence{}, false
	}
	s := strings.Split(string(c), ".")
	if len(s) != 4 || s[0] != "v1" || !optionalOID(s[2], 64) || !optionalOID(s[3], 64) {
		return manualFence{}, false
	}
	n, err := strconv.Atoi(s[1])
	if err != nil || n < 1 || n > manualLogLimit || strconv.Itoa(n) != s[1] {
		return manualFence{}, false
	}
	return manualFence{size: n, id: s[2], digest: s[3]}, true
}

type manualLogRead struct {
	body []byte
	id   string
	info os.FileInfo
}

func manualLog(admin *os.Root, primary string) (manualLogRead, error) {
	if !manualPrimary(primary) {
		return manualLogRead{}, ErrOptionalRefProofAmbiguous
	}
	root := admin
	for _, name := range []string{"logs", "refs", "heads"} {
		next, _, err := openOptionalChild(root, name)
		if err != nil {
			return manualLogRead{}, ErrOptionalRefProofAmbiguous
		}
		defer next.Close()
		root = next
	}
	name := strings.TrimPrefix(primary, "refs/heads/")
	before, err := root.Lstat(name)
	if err != nil || !before.Mode().IsRegular() || before.Size() < 1 || before.Size() > manualLogLimit {
		return manualLogRead{}, ErrOptionalRefProofAmbiguous
	}
	f, err := root.Open(name)
	if err != nil {
		return manualLogRead{}, ErrOptionalRefProofAmbiguous
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !sameManualLogFile(before, opened) {
		return manualLogRead{}, ErrOptionalRefProofAmbiguous
	}
	id, ok := manualFileID(f)
	if !ok {
		return manualLogRead{}, ErrOptionalRefProofAmbiguous
	}
	body, err := io.ReadAll(io.LimitReader(f, manualLogLimit+1))
	final, finalErr := f.Stat()
	visible, visibleErr := root.Lstat(name)
	postID, ok := manualFileID(f)
	if err != nil || finalErr != nil || visibleErr != nil || !ok || postID != id ||
		int64(len(body)) != before.Size() || !sameManualLogFile(before, final) || !sameManualLogFile(before, visible) {
		return manualLogRead{}, ErrOptionalRefProofAmbiguous
	}
	return manualLogRead{body: body, id: id, info: visible}, nil
}

func manualDigest(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func sameManualLogFile(a, b os.FileInfo) bool {
	return a != nil && b != nil && a.Mode().IsRegular() && b.Mode().IsRegular() &&
		os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func sameManualLog(a, b manualLogRead) bool {
	return sameManualLogFile(a.info, b.info) && a.id == b.id && bytes.Equal(a.body, b.body)
}

func latestManualEdge(body []byte, width int) (old, new string, ok bool) {
	if len(body) == 0 || body[len(body)-1] != '\n' {
		return "", "", false
	}
	noNL := body[:len(body)-1]
	line := noNL[bytes.LastIndexByte(noNL, '\n')+1:]
	if len(line) <= 2*width+2 || line[width] != ' ' || line[2*width+1] != ' ' || bytes.ContainsAny(line, "\x00\r") {
		return "", "", false
	}
	old, new = string(line[:width]), string(line[width+1:2*width+1])
	if !optionalOID(old, width) || !optionalOID(new, width) {
		return "", "", false
	}
	// Prove native record framing without treating identity/timestamps as
	// authorization or exposing either. Git permits an absent message.
	who, _, _ := bytes.Cut(line[2*width+2:], []byte{'\t'})
	end := bytes.LastIndex(who, []byte("> "))
	if end < 0 || !bytes.Contains(who[:end], []byte(" <")) {
		return "", "", false
	}
	stamp, zone, found := bytes.Cut(who[end+2:], []byte{' '})
	if !found || len(stamp) == 0 || len(zone) != 5 || (zone[0] != '+' && zone[0] != '-') ||
		bytes.IndexFunc(stamp, func(r rune) bool { return r < '0' || r > '9' }) >= 0 ||
		bytes.IndexFunc(zone[1:], func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
		return "", "", false
	}
	return old, new, true
}

func validManualLog(body []byte, width int) bool {
	if len(body) == 0 {
		return false
	}
	for len(body) > 0 {
		end := bytes.IndexByte(body, '\n')
		if end < 0 {
			return false
		}
		if _, _, ok := latestManualEdge(body[:end+1], width); !ok {
			return false
		}
		body = body[end+1:]
	}
	return true
}

func (r manualLogRead) checkpoint(tip string) (OptionalManualCheckpoint, bool) {
	_, at, ok := latestManualEdge(r.body, len(tip))
	if !ok || r.id == "" || at != tip || !validManualLog(r.body, len(tip)) {
		return "", false
	}
	return OptionalManualCheckpoint(fmt.Sprintf("v1.%d.%s.%s", len(r.body), r.id, manualDigest(r.body))), true
}

func (r manualLogRead) landed(f manualFence, before, exact string) bool {
	if r.id != f.id || len(r.body) <= f.size {
		return false
	}
	prefix, suffix := r.body[:f.size], r.body[f.size:]
	_, tip, ok := latestManualEdge(prefix, len(before))
	if !ok || tip != before || manualDigest(prefix) != f.digest || bytes.Count(suffix, []byte{'\n'}) != 1 {
		return false
	}
	from, to, ok := latestManualEdge(suffix, len(before))
	return ok && from == before && to == exact
}
