// Package binarychat persists token-saving conversation snapshots in a compact,
// integrity-checked binary format and restores the latest workspace chat when
// a new Caveman session starts.
package binarychat

import (
	"bytes"
	"compress/zlib"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	headerLen       = 44
	MaxBinBytes     = 2 * 1024 * 1024
	MaxJSONBytes    = 512 * 1024
	MaxMessages     = 40
	MaxMsgChars     = 2000
	DefaultMaxAge   = 14 * 24 * time.Hour
	DefaultRetakeCh = 6000
)

// magic identifies CVCHAT v1 + zlib deflate (matching src/hooks/caveman-config.js).
var magic = [8]byte{'C', 'V', 'C', 'H', 'A', 'T', 0x01, 0x01}

var (
	ErrInvalidFormat = errors.New("binarychat: invalid binary format")
	ErrCorruptDigest = errors.New("binarychat: payload checksum mismatch")
)

// Message is one clean user or assistant turn persisted in the binary snapshot.
type Message struct {
	Role string `json:"role"`
	Text string `json:"text"`
	TS   int64  `json:"ts,omitempty"`
}

// ChatSnapshot is the versioned payload encoded inside a .chat.bin file.
type ChatSnapshot struct {
	Version         int       `json:"v"`
	SessionID       string    `json:"sessionId"`
	CWD             string    `json:"cwd,omitempty"`
	Provider        string    `json:"provider,omitempty"`
	Model           string    `json:"model,omitempty"`
	Mode            string    `json:"mode,omitempty"`
	SavedAt         int64     `json:"savedAt"`
	TokensSaved     int       `json:"tokensSaved,omitempty"`
	OutputTokens    int       `json:"outputTokens,omitempty"`
	CacheReadTokens int       `json:"cacheReadTokens,omitempty"`
	Turns           int       `json:"turns"`
	Messages        []Message `json:"messages"`
}

// Encode serializes snap into the versioned CVCHAT binary format.
func Encode(snap ChatSnapshot) ([]byte, error) {
	msgs := normalizeMessages(snap.Messages)
	if len(msgs) == 0 {
		return nil, errors.New("binarychat: no messages to encode")
	}
	payload := ChatSnapshot{
		Version:         1,
		SessionID:       strings.TrimSpace(snap.SessionID),
		CWD:             strings.TrimSpace(snap.CWD),
		Provider:        strings.TrimSpace(snap.Provider),
		Model:           strings.TrimSpace(snap.Model),
		Mode:            strings.TrimSpace(snap.Mode),
		SavedAt:         snap.SavedAt,
		TokensSaved:     snap.TokensSaved,
		OutputTokens:    snap.OutputTokens,
		CacheReadTokens: snap.CacheReadTokens,
		Turns:           snap.Turns,
		Messages:        msgs,
	}
	if payload.SavedAt <= 0 {
		payload.SavedAt = time.Now().UTC().UnixMilli()
	}
	if payload.Turns <= 0 {
		payload.Turns = len(msgs)
	}
	jsonBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	for len(jsonBytes) > MaxJSONBytes && len(payload.Messages) > 1 {
		payload.Messages = payload.Messages[1:]
		jsonBytes, err = json.Marshal(payload)
		if err != nil {
			return nil, err
		}
	}
	if len(jsonBytes) > MaxJSONBytes {
		return nil, errors.New("binarychat: snapshot exceeds json cap")
	}
	sum := sha256.Sum256(jsonBytes)
	var compressed bytes.Buffer
	zw, err := zlib.NewWriterLevel(&compressed, 6)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(jsonBytes); err != nil {
		_ = zw.Close()
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	compBytes := compressed.Bytes()
	out := make([]byte, headerLen+len(compBytes))
	copy(out[:8], magic[:])
	binary.BigEndian.PutUint32(out[8:12], uint32(len(compBytes)))
	copy(out[12:44], sum[:])
	copy(out[44:], compBytes)
	if len(out) > MaxBinBytes {
		return nil, errors.New("binarychat: encoded snapshot exceeds binary cap")
	}
	return out, nil
}

// Decode verifies and parses a CVCHAT binary snapshot.
func Decode(raw []byte) (ChatSnapshot, error) {
	var zero ChatSnapshot
	if len(raw) < headerLen || len(raw) > MaxBinBytes {
		return zero, ErrInvalidFormat
	}
	if !bytes.Equal(raw[:8], magic[:]) {
		return zero, ErrInvalidFormat
	}
	payloadLen := int(binary.BigEndian.Uint32(raw[8:12]))
	if payloadLen <= 0 || headerLen+payloadLen != len(raw) {
		return zero, ErrInvalidFormat
	}
	zr, err := zlib.NewReader(bytes.NewReader(raw[headerLen:]))
	if err != nil {
		return zero, ErrInvalidFormat
	}
	defer zr.Close()
	jsonBytes, err := io.ReadAll(io.LimitReader(zr, MaxJSONBytes+1))
	if err != nil || len(jsonBytes) > MaxJSONBytes {
		return zero, ErrInvalidFormat
	}
	actual := sha256.Sum256(jsonBytes)
	if !bytes.Equal(actual[:], raw[12:44]) {
		return zero, ErrCorruptDigest
	}
	var snap ChatSnapshot
	if err := json.Unmarshal(jsonBytes, &snap); err != nil {
		return zero, ErrInvalidFormat
	}
	if snap.Version != 1 || len(snap.Messages) == 0 {
		return zero, ErrInvalidFormat
	}
	return snap, nil
}

// Store persists binary chat snapshots under <root>/sessions and <root>/workspaces.
type Store struct {
	root string
}

// NewStore creates a binary chat store rooted at dir.
func NewStore(dir string) *Store {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	return &Store{root: filepath.Clean(dir)}
}

// Root returns the store's base directory.
func (s *Store) Root() string {
	if s == nil {
		return ""
	}
	return s.root
}

// Save encodes and atomically writes snap by session ID and (when known) by workspace CWD.
func (s *Store) Save(snap ChatSnapshot) error {
	if s == nil || s.root == "" {
		return nil
	}
	encoded, err := Encode(snap)
	if err != nil {
		return err
	}
	if sid := strings.TrimSpace(snap.SessionID); sid != "" {
		if err := writeFileAtomic(s.sessionPath(sid), encoded); err != nil {
			return err
		}
	}
	if cwd := strings.TrimSpace(snap.CWD); cwd != "" {
		if wsPath := s.workspacePath(cwd); wsPath != "" {
			if err := writeFileAtomic(wsPath, encoded); err != nil {
				return err
			}
		}
	}
	return nil
}

// BindSessionCWD associates an already-saved session binary chat with cwd so the
// next session in that workspace can retake it.
func (s *Store) BindSessionCWD(sessionID, cwd string) error {
	if s == nil || s.root == "" {
		return nil
	}
	sid := strings.TrimSpace(sessionID)
	cwd = strings.TrimSpace(cwd)
	if sid == "" || cwd == "" {
		return nil
	}
	raw, err := readFileSafe(s.sessionPath(sid))
	if err != nil {
		return nil
	}
	snap, err := Decode(raw)
	if err != nil {
		return nil
	}
	wsPath := s.workspacePath(cwd)
	if wsPath == "" {
		return nil
	}
	if existingRaw, err := readFileSafe(wsPath); err == nil {
		if existing, derr := Decode(existingRaw); derr == nil && existing.SavedAt > snap.SavedAt {
			return nil
		}
	}
	snap.CWD = cwd
	encoded, err := Encode(snap)
	if err != nil {
		return err
	}
	return writeFileAtomic(wsPath, encoded)
}

// LoadLatestForWorkspace returns the latest valid binary chat for cwd unless it
// belongs to the excluded current session or exceeds maxAge.
func (s *Store) LoadLatestForWorkspace(cwd, excludeSessionID, excludeHostSessionID string, maxAge time.Duration) (ChatSnapshot, bool) {
	var zero ChatSnapshot
	if s == nil || s.root == "" {
		return zero, false
	}
	wsPath := s.workspacePath(cwd)
	if wsPath == "" {
		return zero, false
	}
	raw, err := readFileSafe(wsPath)
	if err != nil {
		return zero, false
	}
	snap, err := Decode(raw)
	if err != nil || len(snap.Messages) == 0 {
		return zero, false
	}
	if maxAge <= 0 {
		maxAge = DefaultMaxAge
	}
	if snap.SavedAt > 0 && time.Since(time.UnixMilli(snap.SavedAt)) > maxAge {
		return zero, false
	}
	if sid := strings.TrimSpace(snap.SessionID); sid != "" {
		if (excludeSessionID != "" && sid == excludeSessionID) || (excludeHostSessionID != "" && sid == excludeHostSessionID) {
			return zero, false
		}
	}
	return snap, true
}

func (s *Store) sessionPath(sessionID string) string {
	return filepath.Join(s.root, "sessions", safeSessionFilename(sessionID)+".chat.bin")
}

func (s *Store) workspacePath(cwd string) string {
	hash := workspaceHash(cwd)
	if hash == "" {
		return ""
	}
	return filepath.Join(s.root, "workspaces", "latest-"+hash+".chat.bin")
}

func safeSessionFilename(sessionID string) string {
	clean := strings.TrimSpace(sessionID)
	if len(clean) > 0 && len(clean) <= 128 && isSafeFilename(clean) {
		return clean
	}
	sum := sha256.Sum256([]byte(clean))
	return "sid-" + hex.EncodeToString(sum[:12])
}

func isSafeFilename(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func workspaceHash(cwd string) string {
	trimmed := strings.TrimSpace(cwd)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		abs = filepath.Clean(trimmed)
	}
	if runtime.GOOS == "windows" {
		abs = strings.ToLower(abs)
	}
	sum := sha256.Sum256([]byte(abs))
	return hex.EncodeToString(sum[:8])
}

func writeFileAtomic(target string, data []byte) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if info, err := os.Lstat(target); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return errors.New("binarychat: refusing symlink target")
	}
	var nonce [4]byte
	_, _ = rand.Read(nonce[:])
	tmp := fmt.Sprintf("%s.tmp.%d.%s", target, os.Getpid(), hex.EncodeToString(nonce[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(tmp)
		if writeErr != nil {
			return writeErr
		}
		return closeErr
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func readFileSafe(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, errors.New("binarychat: invalid file type")
	}
	if info.Size() <= 0 || info.Size() > MaxBinBytes {
		return nil, errors.New("binarychat: file size out of range")
	}
	return os.ReadFile(path)
}

func normalizeMessages(in []Message) []Message {
	out := make([]Message, 0, len(in))
	for _, m := range in {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role != "user" && role != "assistant" {
			continue
		}
		text := strings.TrimSpace(m.Text)
		if text == "" {
			continue
		}
		text = clipUTF8(text, MaxMsgChars)
		out = append(out, Message{Role: role, Text: text, TS: m.TS})
	}
	if len(out) > MaxMessages {
		out = out[len(out)-MaxMessages:]
	}
	return out
}

func clipUTF8(s string, maxChars int) string {
	if utf8.RuneCountInString(s) <= maxChars {
		return s
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= maxChars {
			b.WriteString("...")
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

// FormatRetakeContext formats a saved binary chat snapshot into a bounded,
// chronological restoration block for SessionStart context injection.
func FormatRetakeContext(snap ChatSnapshot, maxChars int) string {
	if len(snap.Messages) == 0 {
		return ""
	}
	if maxChars <= 0 {
		maxChars = DefaultRetakeCh
	}
	sid := snap.SessionID
	if sid == "" {
		sid = "unknown"
	}
	mode := snap.Mode
	if mode == "" {
		mode = "caveman"
	}
	header := fmt.Sprintf("PREVIOUS CAVEMAN CHAT RESTORED (from binary snapshot, session %s, mode: %s, %d messages):", sid, mode, len(snap.Messages))
	selected := make([]string, 0, len(snap.Messages))
	used := len(header)
	for i := len(snap.Messages) - 1; i >= 0; i-- {
		m := snap.Messages[i]
		if (m.Role != "user" && m.Role != "assistant") || strings.TrimSpace(m.Text) == "" {
			continue
		}
		line := "[" + m.Role + "] " + strings.TrimSpace(m.Text)
		if used+len(line)+1 > maxChars {
			if len(selected) == 0 {
				avail := max(80, maxChars-len(header)-16)
				selected = append(selected, "["+m.Role+"] "+clipUTF8(strings.TrimSpace(m.Text), avail))
			}
			break
		}
		selected = append(selected, line)
		used += len(line) + 1
	}
	if len(selected) == 0 {
		return ""
	}
	for l, r := 0, len(selected)-1; l < r; l, r = l+1, r-1 {
		selected[l], selected[r] = selected[r], selected[l]
	}
	return header + "\n" + strings.Join(selected, "\n")
}

// ExtractMessages extracts clean user/assistant turns from a provider request
// body and an optional non-streaming JSON response body.
func ExtractMessages(provider, endpoint string, reqBody, respBody []byte) []Message {
	var root map[string]any
	if len(reqBody) == 0 || json.Unmarshal(reqBody, &root) != nil {
		return nil
	}
	var msgs []Message
	switch strings.ToLower(provider) {
	case "anthropic":
		msgs = extractRoleMessages(root["messages"])
	case "openai", "azure_openai", "openai_compatible", "chatgpt-subscription":
		if strings.Contains(strings.ToLower(endpoint), "responses") {
			msgs = extractResponsesMessages(root["input"])
		} else {
			msgs = extractRoleMessages(root["messages"])
		}
	case "gemini", "vertex":
		if contents, ok := root["contents"].([]any); ok {
			msgs = extractGeminiMessages(contents)
		} else {
			msgs = extractRoleMessages(root["messages"])
		}
	default:
		msgs = extractRoleMessages(root["messages"])
	}
	if len(respBody) > 0 {
		if reply := extractAssistantReply(provider, endpoint, respBody); reply != "" {
			msgs = append(msgs, Message{Role: "assistant", Text: reply})
		}
	}
	return normalizeMessages(msgs)
}

func extractRoleMessages(raw any) []Message {
	arr, _ := raw.([]any)
	out := make([]Message, 0, len(arr))
	for _, item := range arr {
		m, _ := item.(map[string]any)
		role, _ := m["role"].(string)
		role = strings.ToLower(strings.TrimSpace(role))
		if role != "user" && role != "assistant" {
			continue
		}
		if text := extractContentText(m["content"]); text != "" {
			out = append(out, Message{Role: role, Text: text})
		}
	}
	return out
}

func extractResponsesMessages(raw any) []Message {
	if s, ok := raw.(string); ok {
		if clean := cleanMessageText(s); clean != "" {
			return []Message{{Role: "user", Text: clean}}
		}
		return nil
	}
	arr, _ := raw.([]any)
	out := make([]Message, 0, len(arr))
	for _, item := range arr {
		m, _ := item.(map[string]any)
		role, _ := m["role"].(string)
		role = strings.ToLower(strings.TrimSpace(role))
		if role != "user" && role != "assistant" {
			continue
		}
		if text := extractContentText(m["content"]); text != "" {
			out = append(out, Message{Role: role, Text: text})
		}
	}
	return out
}

func extractGeminiMessages(contents []any) []Message {
	out := make([]Message, 0, len(contents))
	for _, item := range contents {
		c, _ := item.(map[string]any)
		role, _ := c["role"].(string)
		switch strings.ToLower(strings.TrimSpace(role)) {
		case "user":
			role = "user"
		case "model", "assistant":
			role = "assistant"
		default:
			continue
		}
		parts, _ := c["parts"].([]any)
		var texts []string
		for _, p := range parts {
			pm, _ := p.(map[string]any)
			if t, _ := pm["text"].(string); t != "" {
				if clean := cleanMessageText(t); clean != "" {
					texts = append(texts, clean)
				}
			}
		}
		if len(texts) > 0 {
			out = append(out, Message{Role: role, Text: strings.Join(texts, "\n")})
		}
	}
	return out
}

func extractContentText(raw any) string {
	if s, ok := raw.(string); ok {
		return cleanMessageText(s)
	}
	blocks, _ := raw.([]any)
	var parts []string
	for _, b := range blocks {
		bm, _ := b.(map[string]any)
		btype, _ := bm["type"].(string)
		if btype != "text" && btype != "input_text" && btype != "output_text" {
			continue
		}
		if t, _ := bm["text"].(string); t != "" {
			if clean := cleanMessageText(t); clean != "" {
				parts = append(parts, clean)
			}
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func extractAssistantReply(provider, endpoint string, respBody []byte) string {
	var root map[string]any
	if json.Unmarshal(respBody, &root) != nil {
		return ""
	}
	switch strings.ToLower(provider) {
	case "anthropic":
		return extractContentText(root["content"])
	case "openai", "azure_openai", "openai_compatible", "chatgpt-subscription":
		if strings.Contains(strings.ToLower(endpoint), "responses") {
			if arr, ok := root["output"].([]any); ok {
				var parts []string
				for _, item := range arr {
					m, _ := item.(map[string]any)
					if t := extractContentText(m["content"]); t != "" {
						parts = append(parts, t)
					}
				}
				return strings.TrimSpace(strings.Join(parts, "\n"))
			}
		}
		if choices, ok := root["choices"].([]any); ok && len(choices) > 0 {
			first, _ := choices[0].(map[string]any)
			msg, _ := first["message"].(map[string]any)
			return extractContentText(msg["content"])
		}
	case "gemini", "vertex":
		if cands, ok := root["candidates"].([]any); ok && len(cands) > 0 {
			first, _ := cands[0].(map[string]any)
			content, _ := first["content"].(map[string]any)
			if parts, ok := content["parts"].([]any); ok {
				var texts []string
				for _, p := range parts {
					pm, _ := p.(map[string]any)
					if t, _ := pm["text"].(string); t != "" {
						if clean := cleanMessageText(t); clean != "" {
							texts = append(texts, clean)
						}
					}
				}
				return strings.TrimSpace(strings.Join(texts, "\n"))
			}
		}
	}
	return ""
}

func cleanMessageText(s string) string {
	t := strings.TrimSpace(s)
	if t == "" {
		return ""
	}
	for _, prefix := range []string{
		"<system-reminder>",
		"<ide_opened_file>",
		"<ide_selection>",
		"<local-command-caveat>",
		"<command-name>",
		"<command-message>",
		"<scheduled-task",
		"[[caveman-session-v1",
	} {
		if strings.HasPrefix(t, prefix) {
			return ""
		}
	}
	return t
}

// ChatBinarySaveEnabled reports whether saving chats in binary is enabled for cwd
// (default true; opt out via CAVEMAN_CHAT_BINARY=0 or "chatBinarySave": false).
func ChatBinarySaveEnabled(cwd string) bool {
	return resolveChatSwitch("CAVEMAN_CHAT_BINARY", "chatBinarySave", cwd)
}

// ChatRetakeEnabled reports whether retaking saved binary chats on new sessions
// is enabled for cwd (default true; opt out via CAVEMAN_CHAT_RETAKE=0 or
// "chatRetake": false).
func ChatRetakeEnabled(cwd string) bool {
	return resolveChatSwitch("CAVEMAN_CHAT_RETAKE", "chatRetake", cwd)
}

func resolveChatSwitch(envKey, jsonField, cwd string) bool {
	if raw, ok := os.LookupEnv(envKey); ok {
		if parsed, ok := parseSwitchValue(raw); ok {
			return parsed
		}
	}
	if cwd != "" {
		dir := filepath.Clean(cwd)
		for i := 0; i < 64; i++ {
			for _, rel := range []string{filepath.Join(".caveman", "config.json"), ".caveman.json"} {
				if val, ok := readJSONSwitch(filepath.Join(dir, rel), jsonField); ok {
					return val
				}
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	for _, cfgPath := range userConfigCandidates() {
		if val, ok := readJSONSwitch(cfgPath, jsonField); ok {
			return val
		}
	}
	return true
}

func userConfigCandidates() []string {
	var paths []string
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return []string{filepath.Join(xdg, "caveman", "config.json")}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	if runtime.GOOS == "windows" {
		if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
			paths = append(paths, filepath.Join(appData, "caveman", "config.json"))
		} else if home != "" {
			paths = append(paths, filepath.Join(home, "AppData", "Roaming", "caveman", "config.json"))
		}
	}
	if home != "" {
		paths = append(paths, filepath.Join(home, ".config", "caveman", "config.json"))
	}
	return paths
}

func readJSONSwitch(path, field string) (bool, bool) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > 256*1024 {
		return false, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, false
	}
	raw = bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf})
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		return false, false
	}
	val, exists := doc[field]
	if !exists {
		return false, false
	}
	switch v := val.(type) {
	case bool:
		return v, true
	case string:
		return parseSwitchValue(v)
	case float64:
		return v != 0, true
	default:
		return false, false
	}
}

func parseSwitchValue(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "on", "yes":
		return true, true
	case "0", "false", "off", "no":
		return false, true
	default:
		return false, false
	}
}
