// TikTok Extractor - aplicație locală care analizează clipuri TikTok cu AI (Gemini)
// Fără dependențe externe (doar biblioteca standard Go).
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "embed"
)

//go:embed index.html
var indexHTML []byte

const appVersion = "2.4.0"

// User-Agent de browser, folosit la cererile către servicii web (tikwm, CDN TikTok).
const browserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/145.0.0.0 Safari/537.36"

// ------------------------- Tipuri -------------------------

type Config struct {
	APIKey string `json:"apiKey"`
	Model  string `json:"model"`
}

type Item struct {
	ID         int64   `json:"id"`
	Type       string  `json:"type"`
	URL        string  `json:"url"`
	Title      string  `json:"title"`
	Author     string  `json:"author"`
	Duration   float64 `json:"duration"`
	Label      string  `json:"label"`
	Prompt     string  `json:"prompt"`
	Result     string  `json:"result"`
	Collection string  `json:"collection"`
	CreatedAt  string  `json:"createdAt"`
}

type Job struct {
	ID      string `json:"id"`
	Stage   string `json:"stage"` // pregatire | instalare | descarcare | incarcare | analiza | colectie | gata | eroare
	Detail  string `json:"detail"`
	Error   string `json:"error"`
	ItemID  int64  `json:"itemId"`
	SugType string `json:"sugType"` // "existenta" | "noua" | ""
	SugName string `json:"sugName"`
}

// ------------------------- Stare globală -------------------------

var (
	exeDir  string
	dataDir string

	cfgMu sync.Mutex
	cfg   Config

	itemsMu sync.Mutex
	items   []Item

	jobsMu sync.Mutex
	jobs   = map[string]*Job{}

	collsMu sync.Mutex
	colls   []string

	apiClient  = &http.Client{Timeout: 90 * time.Second}
	longClient = &http.Client{Timeout: 30 * time.Minute}
)

func geminiBase() string {
	if v := os.Getenv("GEMINI_BASE"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "https://generativelanguage.googleapis.com"
}

// tikwmBase întoarce adresa serviciului public care extrage pozele din postările
// TikTok de tip slideshow (yt-dlp nu le poate lua). Poate fi înlocuit pentru teste.
func tikwmBase() string {
	if v := os.Getenv("TIKWM_BASE"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "https://www.tikwm.com"
}

// isPhotoURL detectează postările TikTok cu poze (slideshow), care au /photo/ în link.
func isPhotoURL(u string) bool {
	return strings.Contains(strings.ToLower(u), "/photo/")
}

// ------------------------- Utilitare -------------------------

func randID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// ------------------------- Persistență -------------------------

func loadConfig() {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	b, err := os.ReadFile(filepath.Join(dataDir, "config.json"))
	if err == nil {
		json.Unmarshal(b, &cfg)
	}
}

func saveConfig() {
	b, _ := json.MarshalIndent(cfg, "", "  ")
	os.WriteFile(filepath.Join(dataDir, "config.json"), b, 0600)
}

func loadItems() {
	itemsMu.Lock()
	defer itemsMu.Unlock()
	b, err := os.ReadFile(filepath.Join(dataDir, "lista.json"))
	if err == nil {
		json.Unmarshal(b, &items)
	}
	if items == nil {
		items = []Item{}
	}
}

func saveItemsLocked() {
	b, _ := json.MarshalIndent(items, "", "  ")
	os.WriteFile(filepath.Join(dataDir, "lista.json"), b, 0644)
}

// ------------------------- Colecții -------------------------

func loadColls() {
	collsMu.Lock()
	defer collsMu.Unlock()
	b, err := os.ReadFile(filepath.Join(dataDir, "colectii.json"))
	if err == nil {
		json.Unmarshal(b, &colls)
	}
	if colls == nil {
		colls = []string{}
	}
	// completează cu colecțiile care apar deja pe notițe
	itemsMu.Lock()
	for _, it := range items {
		if it.Collection != "" && findColl(it.Collection) == "" {
			colls = append(colls, it.Collection)
		}
	}
	itemsMu.Unlock()
}

func saveCollsLocked() {
	b, _ := json.MarshalIndent(colls, "", "  ")
	os.WriteFile(filepath.Join(dataDir, "colectii.json"), b, 0644)
}

// caută o colecție existentă (ignoră majusculele/spațiile); întoarce numele canonic sau ""
func findColl(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	for _, c := range colls {
		if strings.ToLower(strings.TrimSpace(c)) == n {
			return c
		}
	}
	return ""
}

// adaugă colecția dacă nu există; întoarce numele canonic
func addCollLocked(name string) string {
	name = truncate(strings.TrimSpace(name), 80) // plafon de siguranță (nume trimise direct la API)
	if name == "" {
		return ""
	}
	if c := findColl(name); c != "" {
		return c
	}
	colls = append(colls, name)
	saveCollsLocked()
	return name
}

// ------------------------- yt-dlp -------------------------

func ytdlpPath() string {
	if v := os.Getenv("YTDLP_PATH"); v != "" {
		return v
	}
	name := "yt-dlp"
	if runtime.GOOS == "windows" {
		name = "yt-dlp.exe"
	}
	return filepath.Join(exeDir, name)
}

func ytdlpReady() bool {
	_, err := os.Stat(ytdlpPath())
	return err == nil
}

func ensureYtdlp(job *Job) error {
	if ytdlpReady() {
		return nil
	}
	setStage(job, "instalare", "Se descarcă componenta de descărcare clipuri (o singură dată, ~15 MB)")
	var url string
	switch runtime.GOOS {
	case "windows":
		url = "https://github.com/yt-dlp/yt-dlp/releases/latest/download/yt-dlp.exe"
	case "darwin":
		url = "https://github.com/yt-dlp/yt-dlp/releases/latest/download/yt-dlp_macos"
	default:
		url = "https://github.com/yt-dlp/yt-dlp/releases/latest/download/yt-dlp_linux"
	}
	resp, err := longClient.Get(url)
	if err != nil {
		return fmt.Errorf("nu am putut descărca componenta yt-dlp (verifică internetul): %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("descărcarea componentei yt-dlp a eșuat (cod %d)", resp.StatusCode)
	}
	tmp := ytdlpPath() + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, resp.Body)
	f.Close()
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, ytdlpPath())
}

type videoMeta struct {
	Title       string  `json:"title"`
	Uploader    string  `json:"uploader"`
	Channel     string  `json:"channel"`
	Description string  `json:"description"`
	Duration    float64 `json:"duration"`
	Ext         string  `json:"ext"`
}

func friendlyYtdlpError(stderr string) string {
	s := strings.ToLower(stderr)
	switch {
	case strings.Contains(s, "unsupported url"):
		return "Linkul nu pare să fie un clip valid. Copiază linkul direct din TikTok (butonul Share → Copy link)."
	case strings.Contains(s, "404"), strings.Contains(s, "not found"), strings.Contains(s, "unable to find"):
		return "Clipul nu a fost găsit — poate a fost șters sau linkul e greșit."
	case strings.Contains(s, "private"), strings.Contains(s, "login"), strings.Contains(s, "authentication"):
		return "Clipul pare privat sau necesită autentificare — nu poate fi descărcat."
	case strings.Contains(s, "max-filesize"), strings.Contains(s, "file is larger"):
		return "Clipul este prea mare (peste 200 MB)."
	case strings.Contains(s, "getaddrinfo"), strings.Contains(s, "network"), strings.Contains(s, "timed out"), strings.Contains(s, "connection"):
		return "Problemă de internet la descărcarea clipului. Încearcă din nou."
	}
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	last := ""
	if len(lines) > 0 {
		last = lines[len(lines)-1]
	}
	return "Descărcarea clipului a eșuat. Detaliu tehnic: " + truncate(last, 200)
}

// descarcă clipul + metadate; întoarce meta, calea fișierului video și tipul mime
func downloadVideo(job *Job, rawURL, tmpDir string) (*videoMeta, string, string, error) {
	outTpl := filepath.Join(tmpDir, "vid.%(ext)s")
	args := []string{
		"--no-playlist", "--no-warnings", "--restrict-filenames",
		"--max-filesize", "200M",
		"-f", "b[ext=mp4]/b",
		"--no-simulate", "--dump-json",
		"-o", outTpl,
		"--", rawURL, // „--” separă opțiunile de URL: garantează că rawURL nu e citit ca opțiune
	}
	cmd := exec.Command(ytdlpPath(), args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, "", "", errors.New(friendlyYtdlpError(stderr.String()))
	}
	var meta videoMeta
	dec := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
	dec.Decode(&meta)

	// găsește fișierul descărcat
	matches, _ := filepath.Glob(filepath.Join(tmpDir, "vid.*"))
	if len(matches) == 0 {
		return nil, "", "", errors.New("Clipul nu a putut fi salvat local. Încearcă alt link.")
	}
	path := matches[0]
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(path), "."))
	mimes := map[string]string{
		"mp4": "video/mp4", "webm": "video/webm", "mov": "video/quicktime",
		"mkv": "video/x-matroska", "m4a": "audio/mp4", "mp3": "audio/mpeg",
		"flv": "video/x-flv", "3gp": "video/3gpp",
	}
	mime, ok := mimes[ext]
	if !ok {
		mime = "video/mp4"
	}
	return &meta, path, mime, nil
}

// ------------------------- Colecție TikTok (listare) -------------------------

// o intrare din playlist-ul „plat" întors de yt-dlp (doar linkul clipului, fără download)
type flatEntry struct {
	URL        string `json:"url"`
	WebpageURL string `json:"webpage_url"`
}

type flatPlaylist struct {
	Title   string      `json:"title"`
	Entries []flatEntry `json:"entries"`
}

// maxListed limitează câte clipuri LISTĂM dintr-o colecție (siguranță memorie/timp la playlist-uri
// uriașe). Importul efectiv se face în loturi mai mici, controlat din frontend.
const maxListed = 1000

// isTikTokHost acceptă doar tiktok.com și subdomeniile lui (www./vm./vt./m. etc.).
func isTikTokHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	return host == "tiktok.com" || strings.HasSuffix(host, ".tiktok.com")
}

// listCollection întoarce numele colecției TikTok + linkurile clipurilor din ea, FĂRĂ să descarce
// nimic (`--flat-playlist`). Colecția trebuie să fie PUBLICĂ (yt-dlp nu vede colecții private).
func listCollection(job *Job, rawURL string) (string, []string, error) {
	if err := ensureYtdlp(job); err != nil {
		return "", nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	args := []string{
		"--flat-playlist", "--no-warnings",
		"--playlist-end", strconv.Itoa(maxListed), // yt-dlp se oprește singur la maxListed (nu enumera playlist-uri uriașe)
		"--dump-single-json",
		"--", rawURL, // „--” garantează că rawURL nu e citit ca opțiune
	}
	cmd := exec.CommandContext(ctx, ytdlpPath(), args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "", nil, errors.New("Colecția are prea multe clipuri sau internetul e lent — a durat prea mult. Încearcă din nou.")
		}
		log.Printf("[colectie] yt-dlp a eșuat: %s", truncate(stderr.String(), 300))
		return "", nil, errors.New(friendlyYtdlpError(stderr.String()))
	}
	var pl flatPlaylist
	if err := json.Unmarshal(stdout.Bytes(), &pl); err != nil {
		return "", nil, errors.New("Nu am putut citi lista de clipuri din colecție (răspuns neașteptat).")
	}
	name := strings.TrimSpace(pl.Title)
	if name == "" {
		name = "Colecție TikTok"
	}
	name = truncate(name, 60)
	seen := map[string]bool{}
	var urls []string
	for _, e := range pl.Entries {
		u := strings.TrimSpace(e.URL)
		if u == "" {
			u = strings.TrimSpace(e.WebpageURL)
		}
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			continue
		}
		if seen[u] {
			continue
		}
		seen[u] = true
		urls = append(urls, u)
		if len(urls) >= maxListed {
			break
		}
	}
	if len(pl.Entries) > 0 && len(urls) == 0 {
		log.Printf("[colectie] %d intrări în playlist, dar niciun link utilizabil (format url neașteptat de la yt-dlp)", len(pl.Entries))
	}
	return name, urls, nil
}

// ------------------------- Gemini API -------------------------

type geminiError struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}

func friendlyGeminiError(code int, body []byte) string {
	var ge geminiError
	json.Unmarshal(body, &ge)
	msg := ge.Error.Message
	switch {
	case code == 400 && strings.Contains(strings.ToLower(msg), "api key"):
		return "Cheia API Gemini nu este validă. Verifică-o în Setări."
	case code == 401 || code == 403:
		return "Cheia API a fost refuzată de Google. Verifică-o în Setări (poate a fost dezactivată)."
	case code == 429:
		return "Ai atins limita gratuită pe minut/zi. Așteaptă 1-2 minute și încearcă din nou."
	case code == 503 || code == 500:
		return "Serverele Google sunt aglomerate momentan. Încearcă din nou în câteva minute."
	}
	return "Eroare de la serviciul AI: " + truncate(msg, 250)
}

type geminiModel struct {
	Name             string   `json:"name"`
	DisplayName      string   `json:"displayName"`
	SupportedMethods []string `json:"supportedGenerationMethods"`
}

func listModels(apiKey string) ([]geminiModel, error) {
	resp, err := apiClient.Get(geminiBase() + "/v1beta/models?pageSize=1000&key=" + apiKey)
	if err != nil {
		return nil, errors.New("Nu m-am putut conecta la Google. Verifică internetul.")
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return nil, errors.New(friendlyGeminiError(resp.StatusCode, body))
	}
	var out struct {
		Models []geminiModel `json:"models"`
	}
	json.Unmarshal(body, &out)
	return out.Models, nil
}

var versionRe = regexp.MustCompile(`gemini-(\d+(?:\.\d+)?)`)

// alege automat cel mai bun model "flash" gratuit disponibil
func pickModel(models []geminiModel) string {
	type cand struct {
		name string
		ver  float64
	}
	var cands []cand
	collect := func(strict bool) {
		cands = cands[:0]
		for _, m := range models {
			name := strings.TrimPrefix(m.Name, "models/")
			ln := strings.ToLower(name)
			if !strings.Contains(ln, "flash") {
				continue
			}
			ok := false
			for _, meth := range m.SupportedMethods {
				if meth == "generateContent" {
					ok = true
				}
			}
			if !ok {
				continue
			}
			if strict {
				bad := []string{"lite", "image", "live", "tts", "audio", "embed", "exp", "preview", "thinking", "8b"}
				skip := false
				for _, b := range bad {
					if strings.Contains(ln, b) {
						skip = true
						break
					}
				}
				if skip {
					continue
				}
			}
			ver := 0.0
			if mm := versionRe.FindStringSubmatch(ln); mm != nil {
				ver, _ = strconv.ParseFloat(mm[1], 64)
			}
			cands = append(cands, cand{name, ver})
		}
	}
	collect(true)
	if len(cands) == 0 {
		collect(false)
	}
	if len(cands) == 0 {
		return ""
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].ver != cands[j].ver {
			return cands[i].ver > cands[j].ver
		}
		return len(cands[i].name) < len(cands[j].name)
	})
	return cands[0].name
}

// încarcă fișierul video la Gemini (upload "resumable" într-un singur pas)
func geminiUpload(apiKey, path, mime string) (fileURI, fileName string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	st, _ := f.Stat()
	size := st.Size()

	startBody := []byte(`{"file":{"display_name":"tiktok-clip"}}`)
	req, _ := http.NewRequest("POST", geminiBase()+"/upload/v1beta/files?key="+apiKey, bytes.NewReader(startBody))
	req.Header.Set("X-Goog-Upload-Protocol", "resumable")
	req.Header.Set("X-Goog-Upload-Command", "start")
	req.Header.Set("X-Goog-Upload-Header-Content-Length", strconv.FormatInt(size, 10))
	req.Header.Set("X-Goog-Upload-Header-Content-Type", mime)
	req.Header.Set("Content-Type", "application/json")
	resp, err := apiClient.Do(req)
	if err != nil {
		return "", "", errors.New("Nu m-am putut conecta la Google pentru încărcare. Verifică internetul.")
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", "", errors.New(friendlyGeminiError(resp.StatusCode, body))
	}
	uploadURL := resp.Header.Get("X-Goog-Upload-Url")
	if uploadURL == "" {
		return "", "", errors.New("Google nu a acceptat încărcarea fișierului (răspuns neașteptat).")
	}

	req2, _ := http.NewRequest("POST", uploadURL, f)
	req2.ContentLength = size
	req2.Header.Set("X-Goog-Upload-Offset", "0")
	req2.Header.Set("X-Goog-Upload-Command", "upload, finalize")
	resp2, err := longClient.Do(req2)
	if err != nil {
		return "", "", errors.New("Încărcarea clipului la Google a eșuat (internet întrerupt?). Încearcă din nou.")
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != 200 {
		return "", "", errors.New(friendlyGeminiError(resp2.StatusCode, body2))
	}
	var out struct {
		File struct {
			Name  string `json:"name"`
			URI   string `json:"uri"`
			State string `json:"state"`
		} `json:"file"`
	}
	json.Unmarshal(body2, &out)
	if out.File.URI == "" {
		return "", "", errors.New("Google nu a returnat fișierul încărcat (răspuns neașteptat).")
	}
	return out.File.URI, out.File.Name, nil
}

// așteaptă până când fișierul e procesat de Google
func geminiWaitActive(apiKey, fileName string) error {
	deadline := time.Now().Add(4 * time.Minute)
	for time.Now().Before(deadline) {
		resp, err := apiClient.Get(geminiBase() + "/v1beta/" + fileName + "?key=" + apiKey)
		if err != nil {
			return errors.New("Conexiune pierdută în timpul procesării. Încearcă din nou.")
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var out struct {
			State string `json:"state"`
		}
		json.Unmarshal(body, &out)
		switch out.State {
		case "ACTIVE":
			return nil
		case "FAILED":
			return errors.New("Google nu a putut procesa acest clip video. Încearcă alt clip.")
		}
		time.Sleep(2 * time.Second)
	}
	return errors.New("Procesarea clipului durează prea mult. Încearcă din nou.")
}

func geminiDeleteFile(apiKey, fileName string) {
	req, _ := http.NewRequest("DELETE", geminiBase()+"/v1beta/"+fileName+"?key="+apiKey, nil)
	resp, err := apiClient.Do(req)
	if err == nil {
		resp.Body.Close()
	}
}

func geminiGenerate(apiKey, model, fileURI, mime, prompt string) (string, error) {
	parts := []interface{}{
		map[string]interface{}{"file_data": map[string]string{"file_uri": fileURI, "mime_type": mime}},
		map[string]interface{}{"text": prompt},
	}
	return geminiGenerateParts(apiKey, model, parts)
}

// geminiGenerateParts trimite un set de „bucăți" (text, imagini inline, fișiere)
// la Gemini și întoarce textul generat. Folosit atât pentru clipuri video, cât și
// pentru postările cu poze.
func geminiGenerateParts(apiKey, model string, parts []interface{}) (string, error) {
	payload := map[string]interface{}{
		"contents": []interface{}{
			map[string]interface{}{
				"role":  "user",
				"parts": parts,
			},
		},
		"generationConfig": map[string]interface{}{"temperature": 0.4},
	}
	b, _ := json.Marshal(payload)
	url := geminiBase() + "/v1beta/models/" + model + ":generateContent?key=" + apiKey

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt*8) * time.Second)
		}
		resp, err := longClient.Post(url, "application/json", bytes.NewReader(b))
		if err != nil {
			lastErr = errors.New("Conexiunea la serviciul AI a eșuat. Verifică internetul.")
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == 429 || resp.StatusCode == 503 {
			lastErr = errors.New(friendlyGeminiError(resp.StatusCode, body))
			continue
		}
		if resp.StatusCode != 200 {
			return "", errors.New(friendlyGeminiError(resp.StatusCode, body))
		}
		var out struct {
			Candidates []struct {
				Content struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"content"`
				FinishReason string `json:"finishReason"`
			} `json:"candidates"`
			PromptFeedback struct {
				BlockReason string `json:"blockReason"`
			} `json:"promptFeedback"`
		}
		json.Unmarshal(body, &out)
		if out.PromptFeedback.BlockReason != "" {
			return "", errors.New("AI-ul a refuzat să analizeze acest clip (conținut blocat: " + out.PromptFeedback.BlockReason + ").")
		}
		if len(out.Candidates) == 0 {
			return "", errors.New("AI-ul nu a returnat niciun răspuns pentru acest clip.")
		}
		var sb strings.Builder
		for _, p := range out.Candidates[0].Content.Parts {
			sb.WriteString(p.Text)
		}
		text := strings.TrimSpace(sb.String())
		if text == "" {
			return "", errors.New("AI-ul a returnat un răspuns gol. Încearcă din nou.")
		}
		return text, nil
	}
	return "", lastErr
}

// apel Gemini doar-text (fără video) — folosit pentru sugestia de colecție
func geminiGenerateText(apiKey, model, prompt string, jsonMode bool) (string, error) {
	genCfg := map[string]interface{}{"temperature": 0.2}
	if jsonMode {
		genCfg["responseMimeType"] = "application/json"
	}
	payload := map[string]interface{}{
		"contents": []interface{}{
			map[string]interface{}{
				"role":  "user",
				"parts": []interface{}{map[string]interface{}{"text": prompt}},
			},
		},
		"generationConfig": genCfg,
	}
	b, _ := json.Marshal(payload)
	url := geminiBase() + "/v1beta/models/" + model + ":generateContent?key=" + apiKey
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			time.Sleep(7 * time.Second)
		}
		resp, err := apiClient.Post(url, "application/json", bytes.NewReader(b))
		if err != nil {
			lastErr = err
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == 400 && jsonMode {
			// unele modele nu acceptă responseMimeType — reîncearcă fără
			return geminiGenerateText(apiKey, model, prompt, false)
		}
		if resp.StatusCode != 200 {
			lastErr = errors.New(friendlyGeminiError(resp.StatusCode, body))
			continue
		}
		var out struct {
			Candidates []struct {
				Content struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
		}
		json.Unmarshal(body, &out)
		if len(out.Candidates) == 0 {
			lastErr = errors.New("răspuns gol")
			continue
		}
		var sb strings.Builder
		for _, p := range out.Candidates[0].Content.Parts {
			sb.WriteString(p.Text)
		}
		return strings.TrimSpace(sb.String()), nil
	}
	return "", lastErr
}

// întreabă AI-ul în ce colecție s-ar potrivi notița; întoarce ("existenta"|"noua", nume)
func suggestCollection(apiKey, model, title, result string) (string, string) {
	collsMu.Lock()
	existing := make([]string, len(colls))
	copy(existing, colls)
	collsMu.Unlock()

	var sb strings.Builder
	sb.WriteString("Ești un bibliotecar care organizează notițe pe teme (categorii largi), nu pe cuvinte de suprafață. ")
	if len(existing) > 0 {
		sb.WriteString("Colecțiile existente sunt: «" + strings.Join(existing, "», «") + "». ")
		sb.WriteString("REGULĂ IMPORTANTĂ: preferă puternic o colecție existentă. Dacă notița se încadrează chiar și aproximativ în tema uneia, alege-o pe aceea (tip \"existenta\") și scrie numele EXACT cum apare mai sus. Creează o colecție nouă DOAR dacă nicio existentă nu se potrivește ca temă. Nu inventa un nume aproape identic cu unul existent (ex. dacă există «Rețete», nu propune «Gătit» sau «Mâncare»; dacă există «Fitness», nu propune «Sport» sau «Antrenamente»). ")
	} else {
		sb.WriteString("Utilizatorul nu are încă nicio colecție, deci vei propune prima. ")
	}
	sb.WriteString("Notița nouă are titlul: «" + truncate(title, 200) + "» și conținutul: «" + truncate(result, 900) + "». ")
	sb.WriteString("Când propui o colecție nouă, alege o CATEGORIE largă și reutilizabilă (nu titlul notiței), un nume scurt de 1-2 cuvinte în română, cu prima literă mare, de ex. «Investiții», «Rețete», «Fitness», «Călătorii», «Productivitate». ")
	sb.WriteString(`Răspunde DOAR cu JSON valid, exact în forma: {"tip":"existenta","nume":"..."} sau {"tip":"noua","nume":"..."}`)

	raw, err := geminiGenerateText(apiKey, model, sb.String(), true)
	if err != nil {
		log.Printf("[colectie] sugestia a eșuat: %v", err)
		return "", ""
	}
	// curăță eventuale garduri de cod
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "```json")
	raw = strings.TrimPrefix(raw, "```")
	raw = strings.TrimSuffix(raw, "```")
	if i := strings.Index(raw, "{"); i >= 0 {
		if j := strings.LastIndex(raw, "}"); j > i {
			raw = raw[i : j+1]
		}
	}
	var sug struct {
		Tip  string `json:"tip"`
		Nume string `json:"nume"`
	}
	if err := json.Unmarshal([]byte(raw), &sug); err != nil {
		log.Printf("[colectie] JSON invalid de la AI: %s", truncate(raw, 120))
		return "", ""
	}
	sug.Nume = strings.TrimSpace(sug.Nume)
	if sug.Nume == "" {
		return "", ""
	}
	collsMu.Lock()
	canonical := findColl(sug.Nume)
	collsMu.Unlock()
	if canonical != "" {
		return "existenta", canonical
	}
	// colecție nouă: prima literă mare, arată mai îngrijit
	name := truncate(sug.Nume, 40)
	r := []rune(name)
	r[0] = []rune(strings.ToUpper(string(r[0])))[0]
	return "noua", string(r)
}

// ------------------------- Joburi -------------------------

func setStage(job *Job, stage, detail string) {
	jobsMu.Lock()
	job.Stage = stage
	job.Detail = detail
	jobsMu.Unlock()
}

func failJob(job *Job, err error) {
	jobsMu.Lock()
	job.Stage = "eroare"
	job.Error = err.Error()
	jobsMu.Unlock()
	log.Printf("[EROARE] %v", err)
}

// ------------------------- Postări cu poze (slideshow) -------------------------

// răspunsul de la tikwm.com pentru o postare TikTok
type tikwmResp struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		Title    string   `json:"title"` // descrierea/caption-ul postării
		Duration float64  `json:"duration"`
		Images   []string `json:"images"` // slide-urile (gol pentru clipuri video)
		Music    string   `json:"music"`  // URL direct către sunet (mp3)
		Author   struct {
			Nickname string `json:"nickname"`
			UniqueID string `json:"unique_id"`
		} `json:"author"`
	} `json:"data"`
}

// fetchTikwm cere lista de poze + sunet + descriere pentru o postare TikTok.
func fetchTikwm(rawURL string) (*tikwmResp, error) {
	api := tikwmBase() + "/api/?url=" + url.QueryEscape(rawURL)
	req, _ := http.NewRequest("GET", api, nil)
	req.Header.Set("User-Agent", browserUA)
	resp, err := apiClient.Do(req)
	if err != nil {
		return nil, errors.New("Nu m-am putut conecta la serviciul care descarcă pozele. Verifică internetul.")
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 5<<20))
	if resp.StatusCode != 200 {
		return nil, errors.New("Serviciul care descarcă pozele nu răspunde acum. Încearcă din nou peste puțin.")
	}
	var out tikwmResp
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, errors.New("Răspuns neașteptat de la serviciul care descarcă pozele.")
	}
	if out.Code != 0 {
		msg := strings.TrimSpace(out.Msg)
		if msg == "" {
			msg = "eroare necunoscută"
		}
		return nil, errors.New("Nu am putut prelua postarea de pe TikTok: " + msg)
	}
	return &out, nil
}

// httpGetBytes descarcă în memorie conținutul unui URL (cu limită de siguranță).
func httpGetBytes(u string, limit int64) ([]byte, string, error) {
	req, _ := http.NewRequest("GET", u, nil)
	req.Header.Set("User-Agent", browserUA)
	resp, err := longClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, "", fmt.Errorf("cod %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, "", err
	}
	ct := strings.Split(resp.Header.Get("Content-Type"), ";")[0]
	return data, strings.TrimSpace(ct), nil
}

// geminiUploadWait încarcă un fișier la Gemini și așteaptă să fie procesat (ACTIVE).
func geminiUploadWait(apiKey, path, mime string) (fileURI, fileName string, err error) {
	fileURI, fileName, err = geminiUpload(apiKey, path, mime)
	if err != nil {
		return "", "", err
	}
	if err = geminiWaitActive(apiKey, fileName); err != nil {
		geminiDeleteFile(apiKey, fileName)
		return "", "", err
	}
	return fileURI, fileName, nil
}

func buildPhotoPrompt(userPrompt string, tk *tikwmResp) string {
	hasAudio := tk.Data.Music != ""
	var sb strings.Builder
	sb.WriteString("Analizează această postare TikTok cu poze (slideshow). Îți atașez toate imaginile din postare, în ordine")
	if hasAudio {
		sb.WriteString(", plus sunetul (muzica/vocea din fundal)")
	}
	sb.WriteString(".\n\n")
	sb.WriteString("Citește cu atenție TOT textul scris pe fiecare imagine")
	if hasAudio {
		sb.WriteString(" și ascultă ce se spune în sunet")
	}
	sb.WriteString(".\n\n")
	sb.WriteString("SARCINA TA: " + strings.TrimSpace(userPrompt) + "\n\n")
	desc := strings.TrimSpace(tk.Data.Title)
	if desc != "" {
		sb.WriteString("Context suplimentar (descrierea postării de pe TikTok): " + truncate(desc, 3000) + "\n\n")
	}
	sb.WriteString("Reguli: răspunde în limba română (dacă sarcina nu cere explicit altă limbă), organizat, clar și la obiect. Folosește **bold** pentru idei importante și liste unde ajută. Nu inventa informații care nu apar în postare.")
	return sb.String()
}

func buildPrompt(userPrompt string, meta *videoMeta) string {
	var sb strings.Builder
	sb.WriteString("Analizează clipul video atașat: ascultă cu atenție tot ce se vorbește ȘI citește textul care apare scris pe ecran.\n\n")
	sb.WriteString("SARCINA TA: " + strings.TrimSpace(userPrompt) + "\n\n")
	desc := strings.TrimSpace(meta.Description)
	title := strings.TrimSpace(meta.Title)
	if title != "" || desc != "" {
		sb.WriteString("Context suplimentar (titlul/descrierea clipului de pe TikTok): " + truncate(strings.TrimSpace(title+"\n"+desc), 1500) + "\n\n")
	}
	sb.WriteString("Reguli: răspunde în limba română (dacă sarcina nu cere explicit altă limbă), organizat, clar și la obiect. Folosește **bold** pentru idei importante și liste unde ajută. Nu inventa informații care nu apar în clip.")
	return sb.String()
}

// rezultatul analizei unei postări (clip sau poze), înainte de a fi salvat ca notiță
type analysisResult struct {
	Result   string
	Title    string
	Author   string
	Duration float64
	Type     string // "clip" | "foto"
}

func runPipeline(job *Job, rawURL, userPrompt, label, forceColl string) {
	defer func() {
		if r := recover(); r != nil {
			failJob(job, fmt.Errorf("Eroare neașteptată: %v", r))
		}
	}()

	cfgMu.Lock()
	apiKey, model := cfg.APIKey, cfg.Model
	cfgMu.Unlock()
	if apiKey == "" {
		failJob(job, errors.New("Nu ai configurat cheia API. Deschide Setări."))
		return
	}

	tmpDir, err := os.MkdirTemp(dataDir, "clip-*")
	if err != nil {
		failJob(job, err)
		return
	}
	defer os.RemoveAll(tmpDir)

	var res *analysisResult
	if isPhotoURL(rawURL) {
		res, err = analyzePhoto(job, apiKey, model, rawURL, userPrompt, tmpDir)
	} else {
		res, err = analyzeVideo(job, apiKey, model, rawURL, userPrompt, tmpDir)
	}
	if err != nil {
		failJob(job, err)
		return
	}

	// forceColl (import colecție TikTok): notița merge DIRECT în colecția dată, fără să mai
	// întrebăm AI-ul unde s-o punem — economisim un apel Gemini per clip.
	var sugType, sugName, coll string
	if fc := strings.TrimSpace(forceColl); fc != "" {
		collsMu.Lock()
		coll = addCollLocked(fc)
		collsMu.Unlock()
	} else {
		setStage(job, "colectie", "AI-ul caută colecția potrivită pentru notiță…")
		sugType, sugName = suggestCollection(apiKey, model, res.Title, res.Result)
	}

	item := Item{
		ID:         time.Now().UnixMilli(),
		Type:       res.Type,
		URL:        rawURL,
		Title:      truncate(strings.TrimSpace(res.Title), 160),
		Author:     res.Author,
		Duration:   res.Duration,
		Label:      label,
		Prompt:     userPrompt,
		Result:     res.Result,
		Collection: coll,
		CreatedAt:  time.Now().Format(time.RFC3339),
	}
	itemsMu.Lock()
	items = append([]Item{item}, items...)
	saveItemsLocked()
	itemsMu.Unlock()

	jobsMu.Lock()
	job.ItemID = item.ID
	job.Stage = "gata"
	job.Detail = ""
	job.SugType = sugType
	job.SugName = sugName
	jobsMu.Unlock()
	log.Printf("[OK] Analizat: %s (sugestie colecție: %s %s)", truncate(item.Title, 60), sugType, sugName)
}

// analyzeVideo descarcă un clip video cu yt-dlp și îl trimite la Gemini.
func analyzeVideo(job *Job, apiKey, model, rawURL, userPrompt, tmpDir string) (*analysisResult, error) {
	if err := ensureYtdlp(job); err != nil {
		return nil, err
	}

	setStage(job, "descarcare", "Se descarcă clipul de pe TikTok…")
	meta, videoPath, mime, err := downloadVideo(job, rawURL, tmpDir)
	if err != nil {
		return nil, err
	}

	setStage(job, "incarcare", "Se trimite clipul către AI…")
	fileURI, fileName, err := geminiUpload(apiKey, videoPath, mime)
	if err != nil {
		return nil, err
	}
	defer geminiDeleteFile(apiKey, fileName)

	setStage(job, "incarcare", "Google pregătește clipul pentru analiză…")
	if err := geminiWaitActive(apiKey, fileName); err != nil {
		return nil, err
	}

	setStage(job, "analiza", "AI-ul se uită la clip și extrage informațiile…")
	result, err := geminiGenerate(apiKey, model, fileURI, mime, buildPrompt(userPrompt, meta))
	if err != nil {
		return nil, err
	}

	author := meta.Uploader
	if author == "" {
		author = meta.Channel
	}
	return &analysisResult{
		Result:   result,
		Title:    meta.Title,
		Author:   author,
		Duration: meta.Duration,
		Type:     "clip",
	}, nil
}

// analyzePhoto preia pozele + sunetul unei postări-slideshow (via tikwm) și le trimite la Gemini.
func analyzePhoto(job *Job, apiKey, model, rawURL, userPrompt, tmpDir string) (*analysisResult, error) {
	setStage(job, "descarcare", "Se descarcă pozele de pe TikTok…")
	tk, err := fetchTikwm(rawURL)
	if err != nil {
		return nil, err
	}
	if len(tk.Data.Images) == 0 {
		return nil, errors.New("Această postare nu conține poze. Dacă e un clip video, folosește linkul cu /video/ în loc de /photo/.")
	}

	// descarcă slide-urile ca imagini inline (cu o limită de siguranță)
	const maxImages = 25
	var parts []interface{}
	for i, imgURL := range tk.Data.Images {
		if i >= maxImages {
			break
		}
		data, ct, e := httpGetBytes(imgURL, 15<<20)
		if e != nil {
			continue // sar peste o poză care nu s-a descărcat, nu opresc tot
		}
		mime := "image/jpeg"
		if strings.HasPrefix(ct, "image/") {
			mime = ct
		}
		parts = append(parts, map[string]interface{}{
			"inline_data": map[string]string{"mime_type": mime, "data": base64.StdEncoding.EncodeToString(data)},
		})
	}
	if len(parts) == 0 {
		return nil, errors.New("Nu am putut descărca pozele din postare. Încearcă din nou peste puțin.")
	}

	// sunetul (opțional) — dacă lipsește sau nu se poate, mergem mai departe doar cu pozele
	if tk.Data.Music != "" {
		setStage(job, "incarcare", "Se pregătește sunetul postării…")
		if data, ct, e := httpGetBytes(tk.Data.Music, 50<<20); e == nil {
			amime := "audio/mpeg"
			if strings.HasPrefix(ct, "audio/") {
				amime = ct
			}
			audioPath := filepath.Join(tmpDir, "audio.mp3")
			if we := os.WriteFile(audioPath, data, 0644); we == nil {
				if fileURI, fileName, ue := geminiUploadWait(apiKey, audioPath, amime); ue == nil {
					defer geminiDeleteFile(apiKey, fileName)
					parts = append(parts, map[string]interface{}{
						"file_data": map[string]string{"file_uri": fileURI, "mime_type": amime},
					})
				}
			}
		}
	}

	// textul (prompt + descriere) la final
	parts = append(parts, map[string]interface{}{"text": buildPhotoPrompt(userPrompt, tk)})

	setStage(job, "analiza", "AI-ul se uită la poze și extrage informațiile…")
	result, err := geminiGenerateParts(apiKey, model, parts)
	if err != nil {
		return nil, err
	}

	author := tk.Data.Author.UniqueID
	if author == "" {
		author = tk.Data.Author.Nickname
	}
	return &analysisResult{
		Result:   result,
		Title:    tk.Data.Title,
		Author:   author,
		Duration: tk.Data.Duration,
		Type:     "foto",
	}, nil
}

// ------------------------- Handlere HTTP -------------------------

func handleState(w http.ResponseWriter, r *http.Request) {
	cfgMu.Lock()
	hasKey := cfg.APIKey != ""
	model := cfg.Model
	cfgMu.Unlock()
	writeJSON(w, 200, map[string]interface{}{
		"hasKey":  hasKey,
		"model":   model,
		"ytdlp":   ytdlpReady(),
		"version": appVersion,
	})
}

func handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeJSON(w, 405, map[string]string{"error": "metodă greșită"})
		return
	}
	var in struct {
		APIKey string `json:"apiKey"`
		Model  string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "date invalide"})
		return
	}
	in.APIKey = strings.TrimSpace(in.APIKey)
	if in.APIKey == "" {
		writeJSON(w, 400, map[string]string{"error": "Cheia API este goală."})
		return
	}
	models, err := listModels(in.APIKey)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	model := strings.TrimSpace(in.Model)
	if model == "" {
		model = pickModel(models)
	}
	if model == "" {
		writeJSON(w, 400, map[string]string{"error": "Cheia e validă, dar nu am găsit niciun model AI potrivit pe contul tău."})
		return
	}
	cfgMu.Lock()
	cfg.APIKey = in.APIKey
	cfg.Model = model
	saveConfig()
	cfgMu.Unlock()

	var names []string
	for _, m := range models {
		n := strings.TrimPrefix(m.Name, "models/")
		for _, meth := range m.SupportedMethods {
			if meth == "generateContent" && strings.Contains(strings.ToLower(n), "gemini") {
				names = append(names, n)
				break
			}
		}
	}
	sort.Strings(names)
	writeJSON(w, 200, map[string]interface{}{"ok": true, "model": model, "models": names})
}

func handleAnalyze(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeJSON(w, 405, map[string]string{"error": "metodă greșită"})
		return
	}
	var in struct {
		URL       string `json:"url"`
		Prompt    string `json:"prompt"`
		Label     string `json:"label"`
		ForceColl string `json:"forceColl"` // import colecție TikTok: colecția forțată (numele de pe TikTok)
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "date invalide"})
		return
	}
	in.URL = strings.TrimSpace(in.URL)
	in.Prompt = strings.TrimSpace(in.Prompt)
	if !strings.HasPrefix(in.URL, "http://") && !strings.HasPrefix(in.URL, "https://") {
		writeJSON(w, 400, map[string]string{"error": "Lipește un link valid (începe cu https://)."})
		return
	}
	if in.Prompt == "" {
		writeJSON(w, 400, map[string]string{"error": "Alege un buton predefinit sau scrie ce vrei să fac cu clipul."})
		return
	}
	job := &Job{ID: randID(), Stage: "pregatire", Detail: "Pornesc analiza…"}
	jobsMu.Lock()
	jobs[job.ID] = job
	jobsMu.Unlock()
	go runPipeline(job, in.URL, in.Prompt, in.Label, in.ForceColl)
	writeJSON(w, 200, map[string]string{"jobId": job.ID})
}

// POST /api/collection/list {url} -> {name, urls:[...]}
// Listează clipurile dintr-o colecție TikTok publică (fără download). Frontend-ul le bagă apoi
// în coadă, fiecare forțat în colecția cu numele de pe TikTok.
func handleCollectionList(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeJSON(w, 405, map[string]string{"error": "metodă greșită"})
		return
	}
	var in struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "date invalide"})
		return
	}
	in.URL = strings.TrimSpace(in.URL)
	if !strings.HasPrefix(in.URL, "http://") && !strings.HasPrefix(in.URL, "https://") {
		writeJSON(w, 400, map[string]string{"error": "Lipește un link valid de colecție TikTok (începe cu https://)."})
		return
	}
	// Acceptăm DOAR domenii tiktok.com — endpoint-ul dă linkul mai departe la yt-dlp (cerere spre
	// exterior), deci limităm ținta ca să nu poată fi folosit pentru a lovi rețeaua internă (SSRF),
	// mai ales când aplicația va fi expusă în LAN (roadmap v4).
	if pu, perr := url.Parse(in.URL); perr != nil || !isTikTokHost(pu.Hostname()) {
		writeJSON(w, 400, map[string]string{"error": "Linkul trebuie să fie o colecție de pe tiktok.com."})
		return
	}
	name, urls, err := listCollection(&Job{}, in.URL)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if len(urls) == 0 {
		writeJSON(w, 400, map[string]string{"error": "Nu am găsit clipuri în colecție. Verifică linkul și că este o colecție PUBLICĂ (nu privată)."})
		return
	}
	writeJSON(w, 200, map[string]interface{}{"name": name, "urls": urls})
}

func handleJob(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	jobsMu.Lock()
	job, ok := jobs[id]
	var cp Job
	if ok {
		cp = *job
	}
	jobsMu.Unlock()
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "job inexistent"})
		return
	}
	var itemPtr *Item
	if cp.Stage == "gata" && cp.ItemID != 0 {
		itemsMu.Lock()
		for i := range items {
			if items[i].ID == cp.ItemID {
				it := items[i]
				itemPtr = &it
				break
			}
		}
		itemsMu.Unlock()
	}
	writeJSON(w, 200, map[string]interface{}{"job": cp, "item": itemPtr})
}

func handleItems(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		itemsMu.Lock()
		out := make([]Item, len(items))
		copy(out, items)
		itemsMu.Unlock()
		writeJSON(w, 200, out)
	case "DELETE":
		id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
		itemsMu.Lock()
		for i := range items {
			if items[i].ID == id {
				items = append(items[:i], items[i+1:]...)
				break
			}
		}
		saveItemsLocked()
		itemsMu.Unlock()
		writeJSON(w, 200, map[string]bool{"ok": true})
	default:
		writeJSON(w, 405, map[string]string{"error": "metodă greșită"})
	}
}

// GET /api/collections -> lista colecțiilor cu număr de notițe
func handleCollections(w http.ResponseWriter, r *http.Request) {
	collsMu.Lock()
	names := make([]string, len(colls))
	copy(names, colls)
	collsMu.Unlock()

	counts := map[string]int{}
	uncat := 0
	itemsMu.Lock()
	for _, it := range items {
		if it.Collection == "" {
			uncat++
		} else {
			counts[it.Collection]++
		}
	}
	itemsMu.Unlock()

	type collInfo struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	}
	out := []collInfo{}
	for _, n := range names {
		out = append(out, collInfo{n, counts[n]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Count > out[j].Count })
	writeJSON(w, 200, map[string]interface{}{"collections": out, "uncategorized": uncat})
}

// POST /api/item/collection {id, collection} -> mută notița în colecție ("" = fără colecție)
func handleSetCollection(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeJSON(w, 405, map[string]string{"error": "metodă greșită"})
		return
	}
	var in struct {
		ID         int64  `json:"id"`
		Collection string `json:"collection"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "date invalide"})
		return
	}
	name := strings.TrimSpace(in.Collection)
	if name != "" {
		collsMu.Lock()
		name = addCollLocked(name)
		collsMu.Unlock()
	}
	found := false
	itemsMu.Lock()
	for i := range items {
		if items[i].ID == in.ID {
			items[i].Collection = name
			found = true
			break
		}
	}
	if found {
		saveItemsLocked()
	}
	itemsMu.Unlock()
	if !found {
		writeJSON(w, 404, map[string]string{"error": "notița nu a fost găsită"})
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "collection": name})
}

func handlePing(w http.ResponseWriter, r *http.Request) {
	w.Write([]byte("tiktok-extractor"))
}

// POST /api/quit — folosit de o versiune nouă a aplicației ca să preia locul celei vechi
func handleQuit(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeJSON(w, 405, map[string]string{"error": "metodă greșită"})
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
	log.Println("Primit semnal de închidere (probabil pornește o versiune nouă). La revedere!")
	go func() {
		time.Sleep(400 * time.Millisecond)
		os.Exit(0)
	}()
}

// ------------------------- Idei / notițe -------------------------

// promptul de structurare a unei idei brute (folosit de /api/idea useAI și /api/item/structure)
func structurePrompt(text string) string {
	return "Utilizatorul a notat rapid o idee, posibil dezordonat. Transform-o într-o notiță clară, în română. Reguli: nu inventa informații noi, doar organizează și clarifică ce a scris; dacă ideea conține sarcini, pași sau lucruri de făcut, scrie-le ca listă de bifat, fiecare pe linia ei, exact în formatul '- [ ] text'; folosește **bold** pentru cuvinte-cheie și liste normale cu '-' unde ajută. Răspunde DOAR cu JSON valid: {\"titlu\":\"titlu scurt, max 8 cuvinte\",\"continut\":\"notița organizată în markdown\"}. Ideea utilizatorului: «" + text + "»"
}

// extrage {titlu, continut} din răspunsul AI (curăță gardurile de cod ca suggestCollection)
func parseStructured(raw string) (string, string, bool) {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "```json")
	raw = strings.TrimPrefix(raw, "```")
	raw = strings.TrimSuffix(raw, "```")
	if i := strings.Index(raw, "{"); i >= 0 {
		if j := strings.LastIndex(raw, "}"); j > i {
			raw = raw[i : j+1]
		}
	}
	var s struct {
		Titlu    string `json:"titlu"`
		Continut string `json:"continut"`
	}
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return "", "", false
	}
	s.Titlu = strings.TrimSpace(s.Titlu)
	s.Continut = strings.TrimSpace(s.Continut)
	if s.Titlu == "" || s.Continut == "" {
		return "", "", false
	}
	return s.Titlu, s.Continut, true
}

// prima linie a unui text (folosită pentru titlul salvărilor rapide)
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

// pipeline pentru „Salvează cu AI" — structurează ideea, apoi sugerează colecția
func runIdeaPipeline(job *Job, text, apiKey, model string) {
	defer func() {
		if r := recover(); r != nil {
			failJob(job, fmt.Errorf("Eroare neașteptată: %v", r))
		}
	}()

	setStage(job, "analiza", "AI-ul structurează ideea…")
	raw, err := geminiGenerateText(apiKey, model, structurePrompt(text), true)
	titlu, continut, ok := "", "", false
	if err == nil {
		titlu, continut, ok = parseStructured(raw)
	}
	if !ok {
		// dacă AI-ul nu a răspuns cu JSON valid, salvăm ideea așa cum a scris-o utilizatorul
		titlu = truncate(firstLine(text), 60)
		continut = text
	}

	item := Item{
		ID:        time.Now().UnixMilli(),
		Type:      "idee",
		Title:     truncate(titlu, 160),
		Label:     "✨ Idee structurată",
		Prompt:    text,
		Result:    continut,
		CreatedAt: time.Now().Format(time.RFC3339),
	}
	itemsMu.Lock()
	items = append([]Item{item}, items...)
	saveItemsLocked()
	itemsMu.Unlock()

	setStage(job, "colectie", "AI-ul caută colecția potrivită pentru notiță…")
	sugType, sugName := suggestCollection(apiKey, model, item.Title, continut)

	jobsMu.Lock()
	job.ItemID = item.ID
	job.Stage = "gata"
	job.Detail = ""
	job.SugType = sugType
	job.SugName = sugName
	jobsMu.Unlock()
	log.Printf("[OK] Idee structurată: %s (sugestie colecție: %s %s)", truncate(item.Title, 60), sugType, sugName)
}

// POST /api/idea {text, useAI}
func handleIdea(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeJSON(w, 405, map[string]string{"error": "metodă greșită"})
		return
	}
	var in struct {
		Text  string `json:"text"`
		UseAI bool   `json:"useAI"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "date invalide"})
		return
	}
	text := strings.TrimSpace(in.Text)
	if text == "" {
		writeJSON(w, 400, map[string]string{"error": "Scrie mai întâi ideea."})
		return
	}

	if !in.UseAI {
		item := Item{
			ID:        time.Now().UnixMilli(),
			Type:      "idee",
			Title:     truncate(firstLine(text), 60),
			Label:     "⚡ Salvare rapidă",
			Prompt:    "",
			Result:    text,
			CreatedAt: time.Now().Format(time.RFC3339),
		}
		itemsMu.Lock()
		items = append([]Item{item}, items...)
		saveItemsLocked()
		itemsMu.Unlock()
		writeJSON(w, 200, map[string]interface{}{"ok": true, "item": item})
		return
	}

	cfgMu.Lock()
	apiKey, model := cfg.APIKey, cfg.Model
	cfgMu.Unlock()
	if apiKey == "" {
		writeJSON(w, 400, map[string]string{"error": "Nu ai configurat cheia API. Deschide Setări."})
		return
	}
	job := &Job{ID: randID(), Stage: "analiza", Detail: "AI-ul structurează ideea…"}
	jobsMu.Lock()
	jobs[job.ID] = job
	jobsMu.Unlock()
	go runIdeaPipeline(job, text, apiKey, model)
	writeJSON(w, 200, map[string]string{"jobId": job.ID})
}

// POST /api/item/update {id, title, result}
func handleItemUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeJSON(w, 405, map[string]string{"error": "metodă greșită"})
		return
	}
	var in struct {
		ID     int64  `json:"id"`
		Title  string `json:"title"`
		Result string `json:"result"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "date invalide"})
		return
	}
	var updated *Item
	itemsMu.Lock()
	for i := range items {
		if items[i].ID == in.ID {
			items[i].Title = truncate(in.Title, 160)
			items[i].Result = in.Result
			saveItemsLocked()
			it := items[i]
			updated = &it
			break
		}
	}
	itemsMu.Unlock()
	if updated == nil {
		writeJSON(w, 404, map[string]string{"error": "Notița nu a fost găsită."})
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "item": updated})
}

// POST /api/item/develop {id} — sincron (poate dura ~15s)
func handleItemDevelop(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeJSON(w, 405, map[string]string{"error": "metodă greșită"})
		return
	}
	var in struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "date invalide"})
		return
	}
	cfgMu.Lock()
	apiKey, model := cfg.APIKey, cfg.Model
	cfgMu.Unlock()

	var title, result string
	found := false
	itemsMu.Lock()
	for i := range items {
		if items[i].ID == in.ID {
			title = items[i].Title
			result = items[i].Result
			found = true
			break
		}
	}
	itemsMu.Unlock()
	if !found {
		writeJSON(w, 404, map[string]string{"error": "Notița nu a fost găsită."})
		return
	}
	if apiKey == "" {
		writeJSON(w, 400, map[string]string{"error": "Nu ai configurat cheia API. Deschide Setări."})
		return
	}

	prompt := "Iată o notiță a utilizatorului. Titlu: «" + title + "». Conținut: «" + truncate(result, 2500) + "». Adaugă o dezvoltare utilă a acestei idei, în română: 3-5 sugestii concrete de îmbunătățire sau extindere, 2-3 întrebări-cheie la care merită să răspundă, și primii 2-3 pași practici (ca listă '- [ ] '). Fii specific și la obiect, markdown simplu, fără titlu general."
	resp, err := geminiGenerateText(apiKey, model, prompt, false)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	resp = strings.TrimSpace(resp)

	var updated *Item
	itemsMu.Lock()
	for i := range items {
		if items[i].ID == in.ID {
			items[i].Result += "\n\n---\n**💡 Dezvoltare (AI):**\n\n" + resp
			saveItemsLocked()
			it := items[i]
			updated = &it
			break
		}
	}
	itemsMu.Unlock()
	if updated == nil {
		writeJSON(w, 404, map[string]string{"error": "Notița nu a fost găsită."})
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "item": updated})
}

// POST /api/item/structure {id} — sincron; structurează o idee brută
func handleItemStructure(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeJSON(w, 405, map[string]string{"error": "metodă greșită"})
		return
	}
	var in struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "date invalide"})
		return
	}
	cfgMu.Lock()
	apiKey, model := cfg.APIKey, cfg.Model
	cfgMu.Unlock()

	var original string
	found := false
	itemsMu.Lock()
	for i := range items {
		if items[i].ID == in.ID {
			original = items[i].Result
			found = true
			break
		}
	}
	itemsMu.Unlock()
	if !found {
		writeJSON(w, 404, map[string]string{"error": "Notița nu a fost găsită."})
		return
	}
	if apiKey == "" {
		writeJSON(w, 400, map[string]string{"error": "Nu ai configurat cheia API. Deschide Setări."})
		return
	}

	raw, err := geminiGenerateText(apiKey, model, structurePrompt(original), true)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	titlu, continut, ok := parseStructured(raw)
	if !ok {
		writeJSON(w, 400, map[string]string{"error": "AI-ul nu a putut structura notița acum. Încearcă din nou."})
		return
	}

	var updated *Item
	itemsMu.Lock()
	for i := range items {
		if items[i].ID == in.ID {
			items[i].Title = truncate(titlu, 160)
			items[i].Result = continut + "\n\n---\n*Textul original:* " + original
			saveItemsLocked()
			it := items[i]
			updated = &it
			break
		}
	}
	itemsMu.Unlock()
	if updated == nil {
		writeJSON(w, 404, map[string]string{"error": "Notița nu a fost găsită."})
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "item": updated})
}

// ------------------------- Pornire -------------------------

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	cmd.Start()
}

func main() {
	exe, err := os.Executable()
	if err == nil {
		exeDir = filepath.Dir(exe)
	} else {
		exeDir, _ = os.Getwd()
	}
	if v := os.Getenv("APP_DIR"); v != "" {
		exeDir = v
	}
	dataDir = filepath.Join(exeDir, "date")
	os.MkdirAll(dataDir, 0755)

	logFile, err := os.OpenFile(filepath.Join(dataDir, "jurnal.txt"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err == nil {
		log.SetOutput(io.MultiWriter(os.Stdout, logFile))
	}

	loadConfig()
	loadItems()
	loadColls()

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store, must-revalidate")
		w.Write(indexHTML)
	})
	mux.HandleFunc("/api/state", handleState)
	mux.HandleFunc("/api/config", handleConfig)
	mux.HandleFunc("/api/analyze", handleAnalyze)
	mux.HandleFunc("/api/collection/list", handleCollectionList)
	mux.HandleFunc("/api/job", handleJob)
	mux.HandleFunc("/api/items", handleItems)
	mux.HandleFunc("/api/collections", handleCollections)
	mux.HandleFunc("/api/item/collection", handleSetCollection)
	mux.HandleFunc("/api/idea", handleIdea)
	mux.HandleFunc("/api/item/update", handleItemUpdate)
	mux.HandleFunc("/api/item/develop", handleItemDevelop)
	mux.HandleFunc("/api/item/structure", handleItemStructure)
	mux.HandleFunc("/api/ping", handlePing)
	mux.HandleFunc("/api/quit", handleQuit)

	host := os.Getenv("HOST")
	if host == "" {
		host = "127.0.0.1"
	}
	basePort := 8756
	if v := os.Getenv("PORT"); v != "" {
		p, err := strconv.Atoi(v)
		if err == nil {
			basePort = p
		}
	}

	var ln net.Listener
	var port int
	for p := basePort; p < basePort+10; p++ {
		l, err := net.Listen("tcp", fmt.Sprintf("%s:%d", host, p))
		if err == nil {
			ln, port = l, p
			break
		}
		// e deja pornită aplicația (poate o versiune veche)?
		resp, err2 := apiClient.Get(fmt.Sprintf("http://127.0.0.1:%d/api/ping", p))
		if err2 == nil {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if string(b) == "tiktok-extractor" {
				fmt.Println("Am găsit o instanță pornită. Îi cer să se închidă și preiau eu locul…")
				qr, qerr := apiClient.Post(fmt.Sprintf("http://127.0.0.1:%d/api/quit", p), "application/json", nil)
				if qerr == nil {
					qr.Body.Close()
				}
				for i := 0; i < 12; i++ {
					time.Sleep(300 * time.Millisecond)
					l2, err3 := net.Listen("tcp", fmt.Sprintf("%s:%d", host, p))
					if err3 == nil {
						ln, port = l2, p
						break
					}
				}
				if ln != nil {
					break
				}
				fmt.Println("Nu s-a închis (probabil e o versiune mai veche).")
				fmt.Println("ÎNCHIDE fereastra neagră a aplicației vechi, apoi pornește-o din nou pe aceasta.")
				fmt.Println("Apasă Enter pentru a închide…")
				fmt.Scanln()
				return
			}
		}
	}
	if ln == nil {
		fmt.Println("Nu am găsit niciun port liber. Închide alte aplicații și încearcă din nou.")
		fmt.Println("Apasă Enter pentru a închide…")
		fmt.Scanln()
		return
	}

	url := fmt.Sprintf("http://127.0.0.1:%d", port)
	fmt.Println("==========================================================")
	fmt.Println("  TikTok Extractor - pornit cu succes!")
	fmt.Println("  Deschide în browser:", url)
	fmt.Println("  (se deschide automat în câteva secunde)")
	fmt.Println()
	fmt.Println("  NU închide această fereastră cât timp folosești aplicația.")
	fmt.Println("==========================================================")
	log.Printf("Server pornit pe %s", url)

	if os.Getenv("NO_BROWSER") == "" {
		go func() {
			time.Sleep(700 * time.Millisecond)
			openBrowser(url)
		}()
	}

	if err := http.Serve(ln, mux); err != nil {
		log.Fatal(err)
	}
}
