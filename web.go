package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/polymorfa/hypermeow"
	"github.com/polymorfa/hypermeow/appstate"
	"github.com/polymorfa/hypermeow/proto/waE2E"
	"github.com/polymorfa/hypermeow/proto/waHistorySync"
	"github.com/polymorfa/hypermeow/proto/waWeb"
	"github.com/polymorfa/hypermeow/types"
	"github.com/polymorfa/hypermeow/types/events"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

//go:embed webui
var webuiFS embed.FS

type webKonfig struct {
	port   string
	token  string
	device string
	bind   string
	dbPath string
}

type webServer struct {
	cfg    webKonfig
	db     *sql.DB
	antre  chan func()
	subsMu sync.Mutex
	subs   map[chan []byte]struct{}

	mu      sync.Mutex
	clients map[string]*whatsmeow.Client

	kirimTeks     func(ctx context.Context, akun string, jid types.JID, teks string, kutip *webKutip) (types.MessageID, time.Time, error)
	kirimMedia    func(ctx context.Context, akun string, jid types.JID, media webMediaKirim) (types.MessageID, time.Time, *waE2E.Message, error)
	kirimStatus   func(ctx context.Context, akun string, msg *waE2E.Message, media *webMediaKirim) (types.MessageID, time.Time, *waE2E.Message, error)
	namaGrupMu    sync.Mutex
	namaGrup      map[string]bool
	semaiMu       sync.Mutex
	semaiTerakhir map[string]time.Time
	lidMu         sync.Mutex
	lidSudah      map[string]bool

	sinkronMu       sync.Mutex
	sinkronTerakhir map[string]time.Time
	mintaSinkron    func(ctx context.Context, akun string, info *types.MessageInfo) error

	ambilProfilSaya   func(ctx context.Context, akun string) (webProfilSaya, error)
	aturFotoProfil    func(ctx context.Context, akun string, jpeg []byte) error
	aturNamaProfil    func(ctx context.Context, akun string, nama string) error
	aturTentangProfil func(ctx context.Context, akun string, tentang string) error
	kirimTandaStatus  func(ctx context.Context, akun string, perPengirim map[string][]types.MessageID) (int, int)
	unduhMedia        func(ctx context.Context, akun string, unduhan whatsmeow.DownloadableMessage) ([]byte, error)
}

type webProfilSaya struct {
	JID      string `json:"jid"`
	Nama     string `json:"nama"`
	Tentang  string `json:"tentang"`
	Username string `json:"username"`
}

var (
	webGlobalMu      sync.Mutex
	webGlobal        *webServer
	webSudahLogTolak bool
)

func webBacaKonfig() webKonfig {
	cfg := webKonfig{
		port:   strings.TrimSpace(os.Getenv("MYWAGUA_WEB_PORT")),
		token:  os.Getenv("MYWAGUA_WEB_TOKEN"),
		device: strings.TrimSpace(os.Getenv("MYWAGUA_WEB_DEVICE")),
		bind:   strings.TrimSpace(os.Getenv("MYWAGUA_WEB_BIND")),
		dbPath: strings.TrimSpace(os.Getenv("MYWAGUA_WEB_DB")),
	}
	if cfg.bind == "" {
		cfg.bind = "127.0.0.1"
	}
	if cfg.dbPath == "" {
		cfg.dbPath = "mywagua-web.db"
	}
	return cfg
}

func webDaftarDevice(deviceCfg string) []string {
	if daftar, semua := webSaringDevice(deviceCfg); semua {
		return daftar
	}
	var hasil []string
	for _, bagian := range strings.Split(deviceCfg, ",") {
		bagian = strings.TrimSpace(bagian)
		if bagian == "" {
			continue
		}
		if !strings.Contains(bagian, "@") {
			bagian += "@s.whatsapp.net"
		}
		parsed, err := types.ParseJID(bagian)
		if err != nil || parsed.User == "" || parsed.Server != types.DefaultUserServer {
			continue
		}
		jid := parsed.ToNonAD().String()
		duplikat := false
		for _, ada := range hasil {
			if ada == jid {
				duplikat = true
			}
		}
		if !duplikat {
			hasil = append(hasil, jid)
		}
	}
	return hasil
}

func webAkunDiizinkan(deviceCfg string, jid types.JID) bool {
	if webModeSemua(deviceCfg) {
		return jid.Server == types.DefaultUserServer && jid.User != ""
	}
	target := jid.ToNonAD().String()
	for _, device := range webDaftarDevice(deviceCfg) {
		if device == target {
			return true
		}
	}
	return false
}

func webDaftarkanClient(client *whatsmeow.Client) {
	srv := webMulaiJikaPerlu()
	if srv == nil {
		return
	}
	if client.Store.ID != nil && !webAkunDiizinkan(srv.cfg.device, *client.Store.ID) {
		return
	}
	t := &webTangkapan{srv: srv, client: client}
	client.AddEventHandler(t.tangani)
	t.cekIdentitas()
}

func webMulaiJikaPerlu() *webServer {
	webGlobalMu.Lock()
	defer webGlobalMu.Unlock()
	if webGlobal != nil {
		return webGlobal
	}
	cfg := webBacaKonfig()
	if cfg.port == "" {
		return nil
	}
	if cfg.token == "" || len(webDaftarDevice(cfg.device)) == 0 {
		if !webSudahLogTolak {
			webSudahLogTolak = true
			fmt.Println("[mywagua-web] MYWAGUA_WEB_PORT terisi tapi MYWAGUA_WEB_TOKEN/MYWAGUA_WEB_DEVICE kosong, server web tidak dijalankan")
		}
		return nil
	}
	srv, err := webBuatServer(cfg)
	if err != nil {
		fmt.Println("[mywagua-web] gagal menyiapkan server:", err)
		return nil
	}
	alamat := net.JoinHostPort(cfg.bind, cfg.port)
	ln, err := net.Listen("tcp", alamat)
	if err != nil {
		fmt.Println("[mywagua-web] gagal listen", alamat, ":", err)
		return nil
	}
	webGlobal = srv
	go srv.pekerja()
	go func() {
		server := &http.Server{Handler: srv.handler()}
		if err := server.Serve(ln); err != nil {
			fmt.Println("[mywagua-web] server berhenti:", err)
		}
	}()
	fmt.Println("[mywagua-web] jalan di http://" + alamat + " device=" + strings.Join(webDaftarDevice(cfg.device), ","))
	return srv
}

func webBuatServer(cfg webKonfig) (*webServer, error) {
	if dir := filepath.Dir(cfg.dbPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite3", cfg.dbPath+"?_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=on")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	srv := &webServer{
		cfg:             cfg,
		db:              db,
		antre:           make(chan func(), 8192),
		subs:            map[chan []byte]struct{}{},
		clients:         map[string]*whatsmeow.Client{},
		namaGrup:        map[string]bool{},
		semaiTerakhir:   map[string]time.Time{},
		lidSudah:        map[string]bool{},
		sinkronTerakhir: map[string]time.Time{},
	}
	srv.kirimTeks = srv.kirimTeksAsli
	srv.kirimMedia = srv.kirimMediaAsli
	srv.kirimStatus = srv.kirimStatusAsli
	srv.mintaSinkron = srv.mintaSinkronAsli
	srv.ambilProfilSaya = srv.ambilProfilSayaAsli
	srv.aturFotoProfil = srv.aturFotoProfilAsli
	srv.aturNamaProfil = srv.aturNamaProfilAsli
	srv.aturTentangProfil = srv.aturTentangProfilAsli
	srv.kirimTandaStatus = srv.kirimTandaStatusAsli
	if err := srv.buatSkema(); err != nil {
		db.Close()
		return nil, err
	}
	srv.perbaikiTipeLainnya()
	srv.tandaiDihapusLama()
	return srv, nil
}

func (srv *webServer) buatSkema() error {
	var adaAkun int
	srv.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('chats') WHERE name = 'akun'`).Scan(&adaAkun)
	if adaAkun == 0 {
		var adaChats int
		srv.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'chats'`).Scan(&adaChats)
		if adaChats > 0 {
			if err := srv.migrasiSkemaLama(); err != nil {
				return err
			}
		}
	}
	_, err := srv.db.Exec(`
CREATE TABLE IF NOT EXISTS chats (
	akun TEXT NOT NULL,
	jid TEXT NOT NULL,
	nama TEXT NOT NULL DEFAULT '',
	grup INTEGER NOT NULL DEFAULT 0,
	terakhir INTEGER NOT NULL DEFAULT 0,
	belum_dibaca INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (akun, jid)
);
CREATE TABLE IF NOT EXISTS messages (
	akun TEXT NOT NULL,
	id TEXT NOT NULL,
	chat_jid TEXT NOT NULL,
	pengirim_jid TEXT NOT NULL DEFAULT '',
	nama_pengirim TEXT NOT NULL DEFAULT '',
	dari_saya INTEGER NOT NULL DEFAULT 0,
	waktu INTEGER NOT NULL DEFAULT 0,
	tipe TEXT NOT NULL DEFAULT 'text',
	teks TEXT NOT NULL DEFAULT '',
	kutip_id TEXT NOT NULL DEFAULT '',
	kutip_teks TEXT NOT NULL DEFAULT '',
	kutip_pengirim TEXT NOT NULL DEFAULT '',
	media_mime TEXT NOT NULL DEFAULT '',
	media_nama TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT '',
	disebut TEXT NOT NULL DEFAULT '',
	proto BLOB,
	PRIMARY KEY (akun, chat_jid, id)
);
CREATE INDEX IF NOT EXISTS idx_messages_chat_waktu ON messages(akun, chat_jid, waktu DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_messages_id ON messages(akun, id);
CREATE TABLE IF NOT EXISTS status (
	akun TEXT NOT NULL,
	id TEXT NOT NULL,
	pengirim_jid TEXT NOT NULL,
	nama TEXT NOT NULL DEFAULT '',
	dari_saya INTEGER NOT NULL DEFAULT 0,
	waktu INTEGER NOT NULL DEFAULT 0,
	tipe TEXT NOT NULL DEFAULT 'text',
	teks TEXT NOT NULL DEFAULT '',
	media_mime TEXT NOT NULL DEFAULT '',
	latar INTEGER NOT NULL DEFAULT 0,
	dilihat INTEGER NOT NULL DEFAULT 0,
	proto BLOB,
	PRIMARY KEY (akun, pengirim_jid, id)
);
CREATE INDEX IF NOT EXISTS idx_status_akun_waktu ON status(akun, waktu DESC);
`)
	if err != nil {
		return err
	}
	var adaDisebut int
	srv.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('messages') WHERE name = 'disebut'`).Scan(&adaDisebut)
	if adaDisebut == 0 {
		srv.db.Exec(`ALTER TABLE messages ADD COLUMN disebut TEXT NOT NULL DEFAULT ''`)
	}
	var adaDihapus int
	srv.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('messages') WHERE name = 'dihapus'`).Scan(&adaDihapus)
	if adaDihapus == 0 {
		srv.db.Exec(`ALTER TABLE messages ADD COLUMN dihapus INTEGER NOT NULL DEFAULT 0`)
	}
	var adaNamaTersimpan int
	srv.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('chats') WHERE name = 'nama_tersimpan'`).Scan(&adaNamaTersimpan)
	if adaNamaTersimpan == 0 {
		srv.db.Exec(`ALTER TABLE chats ADD COLUMN nama_tersimpan INTEGER NOT NULL DEFAULT 0`)
	}
	batas := time.Now().Add(-24 * time.Hour).UnixMilli()
	srv.db.Exec(`
INSERT OR IGNORE INTO status (akun, id, pengirim_jid, nama, dari_saya, waktu, tipe, teks, media_mime, proto)
SELECT akun, id, pengirim_jid, nama_pengirim, dari_saya, waktu, tipe, teks, media_mime, proto
FROM messages WHERE chat_jid = 'status@broadcast' AND waktu > ? AND tipe IN ('text', 'image', 'video', 'audio')`, batas)
	srv.db.Exec(`DELETE FROM messages WHERE chat_jid = 'status@broadcast'`)
	srv.db.Exec(`DELETE FROM chats WHERE jid = 'status@broadcast'`)
	srv.bersihkanStatusLama()
	return nil
}

func (srv *webServer) bersihkanStatusLama() {
	batas := time.Now().Add(-24 * time.Hour).UnixMilli()
	srv.db.Exec(`DELETE FROM status WHERE waktu <= ?`, batas)
}

func (srv *webServer) migrasiSkemaLama() error {
	daftar := webDaftarDevice(srv.cfg.device)
	akunAwal := ""
	if len(daftar) > 0 {
		akunAwal = daftar[0]
	}
	var adaMessages int
	srv.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'messages'`).Scan(&adaMessages)
	var jumlahChat, jumlahPesan int
	srv.db.QueryRow(`SELECT COUNT(*) FROM chats`).Scan(&jumlahChat)
	if adaMessages > 0 {
		srv.db.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&jumlahPesan)
	}
	tx, err := srv.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	langkah := []string{
		`CREATE TABLE chats_baru (
			akun TEXT NOT NULL,
			jid TEXT NOT NULL,
			nama TEXT NOT NULL DEFAULT '',
			grup INTEGER NOT NULL DEFAULT 0,
			terakhir INTEGER NOT NULL DEFAULT 0,
			belum_dibaca INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (akun, jid)
		)`,
		`CREATE TABLE messages_baru (
			akun TEXT NOT NULL,
			id TEXT NOT NULL,
			chat_jid TEXT NOT NULL,
			pengirim_jid TEXT NOT NULL DEFAULT '',
			nama_pengirim TEXT NOT NULL DEFAULT '',
			dari_saya INTEGER NOT NULL DEFAULT 0,
			waktu INTEGER NOT NULL DEFAULT 0,
			tipe TEXT NOT NULL DEFAULT 'text',
			teks TEXT NOT NULL DEFAULT '',
			kutip_id TEXT NOT NULL DEFAULT '',
			kutip_teks TEXT NOT NULL DEFAULT '',
			kutip_pengirim TEXT NOT NULL DEFAULT '',
			media_mime TEXT NOT NULL DEFAULT '',
			media_nama TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT '',
			proto BLOB,
			PRIMARY KEY (akun, chat_jid, id)
		)`,
	}
	for _, query := range langkah {
		if _, err := tx.Exec(query); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO chats_baru (akun, jid, nama, grup, terakhir, belum_dibaca)
		SELECT ?, jid, nama, grup, terakhir, belum_dibaca FROM chats`, akunAwal); err != nil {
		return err
	}
	if adaMessages > 0 {
		if _, err := tx.Exec(`INSERT INTO messages_baru (akun, id, chat_jid, pengirim_jid, nama_pengirim, dari_saya, waktu, tipe, teks, kutip_id, kutip_teks, kutip_pengirim, media_mime, media_nama, status, proto)
			SELECT ?, id, chat_jid, pengirim_jid, nama_pengirim, dari_saya, waktu, tipe, teks, kutip_id, kutip_teks, kutip_pengirim, media_mime, media_nama, status, proto FROM messages`, akunAwal); err != nil {
			return err
		}
		if _, err := tx.Exec(`DROP TABLE messages`); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DROP TABLE chats`); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE chats_baru RENAME TO chats`); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE messages_baru RENAME TO messages`); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	fmt.Println("[mywagua-web] skema lama dimigrasi ke multi-akun:", jumlahChat, "chat dan", jumlahPesan, "pesan jadi milik", akunAwal)
	return nil
}

func (srv *webServer) perbaikiTipeLainnya() int {
	rows, err := srv.db.Query(`SELECT akun, id, chat_jid, pengirim_jid, nama_pengirim, dari_saya, waktu, proto FROM messages WHERE (tipe IN ('lainnya', 'placeholder') OR (tipe = 'system' AND (teks = 'Pesan sistem' OR teks LIKE '% menyebut grup ini'))) AND proto IS NOT NULL LIMIT 5000`)
	if err != nil {
		return 0
	}
	type baris struct {
		akun, id, chat, pengirim, nama string
		dariSaya                       int
		waktu                          int64
		proto                          []byte
	}
	var daftar []baris
	for rows.Next() {
		var b baris
		if err := rows.Scan(&b.akun, &b.id, &b.chat, &b.pengirim, &b.nama, &b.dariSaya, &b.waktu, &b.proto); err == nil {
			daftar = append(daftar, b)
		}
	}
	rows.Close()
	jumlah := 0
	for _, b := range daftar {
		m := &waE2E.Message{}
		if err := proto.Unmarshal(b.proto, m); err != nil {
			continue
		}
		chatJID, errChat := types.ParseJID(b.chat)
		pengirimJID, errPengirim := types.ParseJID(b.pengirim)
		if errChat != nil || errPengirim != nil {
			continue
		}
		p, _ := webEkstrak(&events.Message{
			Info: types.MessageInfo{
				ID:        types.MessageID(b.id),
				PushName:  b.nama,
				Timestamp: time.UnixMilli(b.waktu),
				MessageSource: types.MessageSource{
					Chat:     chatJID,
					Sender:   pengirimJID,
					IsFromMe: b.dariSaya == 1,
					IsGroup:  chatJID.Server == types.GroupServer,
				},
			},
			Message: m,
		}, nil)
		if (p.Tipe == "lainnya" && p.Teks == "") || p.Tipe == "placeholder" || (p.Tipe == "system" && p.Teks == "Pesan sistem") {
			continue
		}
		if _, err := srv.db.Exec(`UPDATE messages SET tipe = ?, teks = CASE WHEN ? != '' THEN ? ELSE teks END, kutip_id = CASE WHEN ? != '' THEN ? ELSE kutip_id END, kutip_teks = CASE WHEN ? != '' THEN ? ELSE kutip_teks END, kutip_pengirim = CASE WHEN ? != '' THEN ? ELSE kutip_pengirim END, media_mime = CASE WHEN ? != '' THEN ? ELSE media_mime END, media_nama = CASE WHEN ? != '' THEN ? ELSE media_nama END WHERE akun = ? AND chat_jid = ? AND id = ?`,
			p.Tipe, p.Teks, p.Teks, p.KutipID, p.KutipID, p.KutipTeks, p.KutipTeks, p.KutipPengirim, p.KutipPengirim, p.MediaMime, p.MediaMime, p.MediaNama, p.MediaNama, b.akun, b.chat, b.id); err == nil {
			jumlah++
		}
	}
	if res, err := srv.db.Exec(`UPDATE messages SET tipe = 'sembunyi' WHERE tipe = 'lainnya' AND proto IS NULL`); err == nil {
		if n, _ := res.RowsAffected(); n > 0 {
			fmt.Println("[mywagua-web] pesan stub lama tanpa proto disembunyikan:", n, "baris")
			jumlah += int(n)
		}
	}
	if jumlah > 0 {
		fmt.Println("[mywagua-web] tipe pesan lama diperbaiki dari proto:", jumlah, "baris")
	}
	return jumlah
}

func (srv *webServer) tandaiDihapusLama() int {
	rows, err := srv.db.Query(`SELECT akun, chat_jid, kutip_id FROM messages WHERE tipe = 'system' AND teks = 'Pesan dihapus' AND kutip_id != ''`)
	if err != nil {
		return 0
	}
	type target struct{ akun, chat, id string }
	var daftar []target
	for rows.Next() {
		var t target
		if err := rows.Scan(&t.akun, &t.chat, &t.id); err == nil {
			daftar = append(daftar, t)
		}
	}
	rows.Close()
	jumlah := 0
	for _, t := range daftar {
		if res, err := srv.db.Exec(`UPDATE messages SET dihapus = 1 WHERE akun = ? AND chat_jid = ? AND id = ? AND dihapus = 0`, t.akun, t.chat, t.id); err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				jumlah++
			}
		}
	}
	srv.db.Exec(`UPDATE messages SET tipe = 'sembunyi', teks = '' WHERE tipe = 'system' AND teks = 'Pesan dihapus'`)
	if jumlah > 0 {
		fmt.Println("[mywagua-web] pesan lama ditandai dihapus:", jumlah)
	}
	return jumlah
}

func (srv *webServer) pekerja() {
	for kerja := range srv.antre {
		func() {
			defer func() {
				if r := recover(); r != nil {
					fmt.Println("[mywagua-web] pekerja panic:", r)
				}
			}()
			kerja()
		}()
	}
}

func (srv *webServer) antrekan(kerja func()) bool {
	select {
	case srv.antre <- kerja:
		return true
	default:
		fmt.Println("[mywagua-web] antrean penuh, event dibuang")
		return false
	}
}

func (srv *webServer) daftarClient(akun string, client *whatsmeow.Client) {
	srv.mu.Lock()
	srv.clients[akun] = client
	srv.mu.Unlock()
	srv.siarkan(map[string]any{"type": "me", "akun": akun, "jid": akun})
	srv.mulaiSemai(akun, client)
	srv.mulaiPerbaikiLID(akun, client)
}

func webTeleponDariLID(client *whatsmeow.Client, lid types.JID) (types.JID, bool) {
	if client == nil || client.Store == nil || client.Store.LIDs == nil || lid.Server != types.HiddenUserServer {
		return types.JID{}, false
	}
	ctx, batal := context.WithTimeout(context.Background(), 3*time.Second)
	defer batal()
	pn, err := client.Store.LIDs.GetPNForLID(ctx, lid.ToNonAD())
	if err != nil || pn.User == "" || pn.Server != types.DefaultUserServer {
		return types.JID{}, false
	}
	return pn.ToNonAD(), true
}

func webJIDTampil(jid types.JID, alt types.JID, client *whatsmeow.Client) types.JID {
	if jid.Server != types.HiddenUserServer {
		return jid.ToNonAD()
	}
	if alt.User != "" && alt.Server == types.DefaultUserServer {
		return alt.ToNonAD()
	}
	if pn, ok := webTeleponDariLID(client, jid); ok {
		return pn
	}
	return jid.ToNonAD()
}

func webJIDTampilStr(s string, client *whatsmeow.Client) string {
	if s == "" {
		return s
	}
	jid, err := types.ParseJID(s)
	if err != nil {
		return s
	}
	return webJIDTampil(jid, types.JID{}, client).String()
}

func (srv *webServer) mulaiPerbaikiLID(akun string, client *whatsmeow.Client) {
	if client == nil || client.Store == nil || client.Store.LIDs == nil {
		return
	}
	srv.lidMu.Lock()
	if srv.lidSudah[akun] {
		srv.lidMu.Unlock()
		return
	}
	srv.lidSudah[akun] = true
	srv.lidMu.Unlock()
	terantre := srv.antrekan(func() {
		jumlah := srv.perbaikiLID(akun, func(lid types.JID) (types.JID, bool) {
			return webTeleponDariLID(client, lid)
		})
		if jumlah > 0 {
			fmt.Println("[mywagua-web] LID lama diperbaiki jadi nomor telepon untuk", akun, ":", jumlah, "baris")
			srv.siarkan(map[string]any{"type": "riwayat", "akun": akun})
		}
	})
	if !terantre {
		srv.lidMu.Lock()
		delete(srv.lidSudah, akun)
		srv.lidMu.Unlock()
	}
}

func (srv *webServer) perbaikiLID(akun string, pemecah func(types.JID) (types.JID, bool)) int {
	rows, err := srv.db.Query(`
SELECT DISTINCT pengirim_jid FROM messages WHERE akun = ? AND pengirim_jid LIKE '%@lid'
UNION SELECT DISTINCT kutip_pengirim FROM messages WHERE akun = ? AND kutip_pengirim LIKE '%@lid'
UNION SELECT DISTINCT chat_jid FROM messages WHERE akun = ? AND chat_jid LIKE '%@lid'
UNION SELECT DISTINCT jid FROM chats WHERE akun = ? AND jid LIKE '%@lid'
LIMIT 5000`, akun, akun, akun, akun)
	if err != nil {
		fmt.Println("[mywagua-web] perbaiki LID gagal baca:", err)
		return 0
	}
	var daftar []string
	for rows.Next() {
		var lid string
		if err := rows.Scan(&lid); err == nil && lid != "" {
			daftar = append(daftar, lid)
		}
	}
	rows.Close()
	if len(daftar) == 0 {
		return 0
	}
	tx, err := srv.db.Begin()
	if err != nil {
		fmt.Println("[mywagua-web] perbaiki LID gagal mulai transaksi:", err)
		return 0
	}
	defer tx.Rollback()
	jumlah := 0
	hitung := func(hasil sql.Result, err error) bool {
		if err != nil {
			fmt.Println("[mywagua-web] perbaiki LID gagal update:", err)
			return false
		}
		n, _ := hasil.RowsAffected()
		jumlah += int(n)
		return true
	}
	for _, lidStr := range daftar {
		lid, err := types.ParseJID(lidStr)
		if err != nil {
			continue
		}
		pnJID, ok := pemecah(lid)
		if !ok || pnJID.User == "" || pnJID.Server != types.DefaultUserServer {
			continue
		}
		pn := pnJID.ToNonAD().String()
		langkah := []struct {
			query string
			args  []any
		}{
			{`UPDATE messages SET pengirim_jid = ? WHERE akun = ? AND pengirim_jid = ?`, []any{pn, akun, lidStr}},
			{`UPDATE messages SET kutip_pengirim = ? WHERE akun = ? AND kutip_pengirim = ?`, []any{pn, akun, lidStr}},
			{`UPDATE OR IGNORE messages SET chat_jid = ? WHERE akun = ? AND chat_jid = ?`, []any{pn, akun, lidStr}},
			{`DELETE FROM messages WHERE akun = ? AND chat_jid = ? AND EXISTS (
				SELECT 1 FROM messages lain WHERE lain.akun = messages.akun AND lain.chat_jid = ? AND lain.id = messages.id
			)`, []any{akun, lidStr, pn}},
		}
		for _, l := range langkah {
			if !hitung(tx.Exec(l.query, l.args...)) {
				return 0
			}
		}
		var adaPN int
		tx.QueryRow(`SELECT COUNT(*) FROM chats WHERE akun = ? AND jid = ?`, akun, pn).Scan(&adaPN)
		if adaPN > 0 {
			if !hitung(tx.Exec(`
UPDATE chats SET
	nama = CASE WHEN nama = '' THEN COALESCE((SELECT nama FROM chats WHERE akun = ? AND jid = ?), '') ELSE nama END,
	terakhir = MAX(terakhir, COALESCE((SELECT terakhir FROM chats WHERE akun = ? AND jid = ?), 0)),
	belum_dibaca = belum_dibaca + COALESCE((SELECT belum_dibaca FROM chats WHERE akun = ? AND jid = ?), 0)
WHERE akun = ? AND jid = ?`, akun, lidStr, akun, lidStr, akun, lidStr, akun, pn)) {
				return 0
			}
			if !hitung(tx.Exec(`DELETE FROM chats WHERE akun = ? AND jid = ?`, akun, lidStr)) {
				return 0
			}
		} else {
			if !hitung(tx.Exec(`UPDATE chats SET jid = ? WHERE akun = ? AND jid = ?`, pn, akun, lidStr)) {
				return 0
			}
		}
	}
	if err := tx.Commit(); err != nil {
		fmt.Println("[mywagua-web] perbaiki LID gagal commit:", err)
		return 0
	}
	return jumlah
}

type webSemai struct {
	jid       string
	nama      string
	grup      bool
	tersimpan bool
}

func (srv *webServer) semaiChat(akun string, daftar []webSemai) int {
	jumlah := 0
	for _, semai := range daftar {
		if semai.jid == "" {
			continue
		}
		_, err := srv.db.Exec(`
INSERT INTO chats (akun, jid, nama, grup, terakhir, belum_dibaca, nama_tersimpan) VALUES (?, ?, ?, ?, 0, 0, ?)
ON CONFLICT(akun, jid) DO UPDATE SET
	nama = CASE
		WHEN excluded.grup = 1 AND chats.nama != '' THEN chats.nama
		WHEN excluded.grup = 0 AND excluded.nama_tersimpan = 1 AND excluded.nama != '' THEN excluded.nama
		WHEN chats.nama_tersimpan = 1 AND chats.grup = 0 THEN chats.nama
		WHEN excluded.nama != '' THEN excluded.nama
		ELSE chats.nama END,
	nama_tersimpan = MAX(chats.nama_tersimpan, excluded.nama_tersimpan),
	grup = excluded.grup
`, akun, semai.jid, semai.nama, boolKeInt(semai.grup), boolKeInt(semai.tersimpan))
		if err == nil {
			jumlah++
		}
	}
	return jumlah
}

func (srv *webServer) mulaiSemai(akun string, client *whatsmeow.Client) {
	if client == nil || !client.IsLoggedIn() {
		return
	}
	srv.semaiMu.Lock()
	if terakhir, ok := srv.semaiTerakhir[akun]; ok && time.Since(terakhir) < 5*time.Minute {
		srv.semaiMu.Unlock()
		return
	}
	srv.semaiTerakhir[akun] = time.Now()
	srv.semaiMu.Unlock()
	go func() {
		ctx, batal := context.WithTimeout(context.Background(), 90*time.Second)
		defer batal()
		var daftar []webSemai
		grup, err := client.GetJoinedGroups(ctx)
		if err != nil {
			fmt.Println("[mywagua-web] semai daftar grup gagal untuk", akun, ":", err)
			srv.semaiMu.Lock()
			delete(srv.semaiTerakhir, akun)
			srv.semaiMu.Unlock()
			return
		}
		for _, info := range grup {
			daftar = append(daftar, webSemai{jid: info.JID.ToNonAD().String(), nama: info.Name, grup: true, tersimpan: true})
		}
		jumlahGrup := len(daftar)
		if err := client.FetchAppState(ctx, appstate.WAPatchCriticalUnblockLow, false, false); err != nil {
			fmt.Println("[mywagua-web] sinkron kontak HP gagal untuk", akun, ":", err)
		}
		if client.Store.Contacts != nil {
			kontak, err := client.Store.Contacts.GetAllContacts(ctx)
			if err != nil {
				fmt.Println("[mywagua-web] semai kontak gagal untuk", akun, ":", err)
			} else {
				perJID := map[string]webSemai{}
				for jid, info := range kontak {
					tampil := webJIDTampil(jid, types.JID{}, client)
					if tampil.Server != types.DefaultUserServer || tampil.String() == akun {
						continue
					}
					nama := info.FullName
					tersimpan := nama != ""
					if nama == "" {
						nama = info.FirstName
						tersimpan = nama != ""
					}
					if nama == "" {
						nama = info.PushName
					}
					if nama == "" {
						nama = info.BusinessName
					}
					if nama == "" {
						continue
					}
					baru := webSemai{jid: tampil.String(), nama: nama, tersimpan: tersimpan}
					if lama, ada := perJID[baru.jid]; !ada || (baru.tersimpan && !lama.tersimpan) {
						perJID[baru.jid] = baru
					}
				}
				for _, semai := range perJID {
					daftar = append(daftar, semai)
				}
			}
		}
		jumlah := srv.semaiChat(akun, daftar)
		fmt.Println("[mywagua-web] daftar chat disemai untuk", akun, ":", jumlahGrup, "grup,", jumlah-jumlahGrup, "kontak")
		srv.siarkan(map[string]any{"type": "riwayat", "akun": akun})
	}()
}

func (srv *webServer) ambilClient(akun string) *whatsmeow.Client {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return srv.clients[akun]
}

type webAkun struct {
	JID         string `json:"jid"`
	Nama        string `json:"nama"`
	Terhubung   bool   `json:"terhubung"`
	Masuk       bool   `json:"masuk"`
	BelumDibaca int    `json:"belum_dibaca"`
}

func (srv *webServer) daftarAkun() []webAkun {
	srv.mu.Lock()
	clients := make(map[string]*whatsmeow.Client, len(srv.clients))
	for akun, client := range srv.clients {
		clients[akun] = client
	}
	srv.mu.Unlock()
	hasil := []webAkun{}
	for akun, client := range clients {
		a := webAkun{JID: akun, Nama: client.Store.PushName,
			Terhubung: client.IsConnected(), Masuk: client.IsLoggedIn()}
		srv.db.QueryRow(`SELECT COALESCE(SUM(belum_dibaca), 0) FROM chats WHERE akun = ?`, akun).Scan(&a.BelumDibaca)
		hasil = append(hasil, a)
	}
	urutan := map[string]int{}
	for i, device := range webDaftarDevice(srv.cfg.device) {
		urutan[device] = i
	}
	sort.Slice(hasil, func(i, j int) bool {
		oi, oki := urutan[hasil[i].JID]
		oj, okj := urutan[hasil[j].JID]
		if oki && okj && oi != oj {
			return oi < oj
		}
		if oki != okj {
			return oki
		}
		return hasil[i].JID < hasil[j].JID
	})
	return hasil
}

func (srv *webServer) siarkan(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	srv.subsMu.Lock()
	defer srv.subsMu.Unlock()
	for ch := range srv.subs {
		select {
		case ch <- data:
		default:
		}
	}
}

type webTangkapan struct {
	srv    *webServer
	client *whatsmeow.Client
	mu     sync.Mutex
	akun   string
}

func (t *webTangkapan) cekIdentitas() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.akun != "" {
		return t.akun
	}
	id := t.client.Store.ID
	if id == nil {
		return ""
	}
	if !webAkunDiizinkan(t.srv.cfg.device, *id) {
		return ""
	}
	t.akun = id.ToNonAD().String()
	t.srv.daftarClient(t.akun, t.client)
	return t.akun
}

func (srv *webServer) perbaruiNamaChat(akun, jid, nama string, grup bool, buatBaru bool, tersimpan bool) {
	if jid == "" || nama == "" || jid == akun {
		return
	}
	if buatBaru && !grup {
		srv.semaiChat(akun, []webSemai{{jid: jid, nama: nama, grup: grup, tersimpan: tersimpan}})
	} else {
		if buatBaru {
			srv.db.Exec(`INSERT OR IGNORE INTO chats (akun, jid, nama, grup) VALUES (?, ?, ?, 1)`, akun, jid, nama)
		}
		hasil, err := srv.db.Exec(`UPDATE chats SET nama = ?, nama_tersimpan = MAX(nama_tersimpan, ?) WHERE akun = ? AND jid = ? AND nama != ? AND (? = 1 OR nama_tersimpan = 0)`,
			nama, boolKeInt(tersimpan), akun, jid, nama, boolKeInt(tersimpan))
		if err != nil {
			return
		}
		if n, _ := hasil.RowsAffected(); n == 0 {
			return
		}
	}
	srv.siarkan(map[string]any{"type": "chat", "akun": akun, "chat": jid, "nama": nama, "grup": grup})
}

func (t *webTangkapan) tangani(evt interface{}) {
	akun := t.cekIdentitas()
	if akun == "" {
		return
	}
	srv := t.srv
	client := t.client
	switch e := evt.(type) {
	case *events.Connected:
		srv.mulaiSemai(akun, client)
		srv.mulaiPerbaikiLID(akun, client)
	case *events.Message:
		srv.antrekan(func() { srv.simpanPesan(akun, client, e, false, true) })
	case *events.HistorySync:
		srv.antrekan(func() { srv.serapRiwayat(akun, client, e) })
	case *events.Receipt:
		srv.antrekan(func() { srv.serapTanda(akun, client, e) })
	case *events.ChatPresence:
		state := "paused"
		if e.State == types.ChatPresenceComposing {
			state = "composing"
		}
		srv.siarkan(map[string]any{
			"type":     "mengetik",
			"akun":     akun,
			"chat":     webJIDTampil(e.Chat, e.SenderAlt, client).String(),
			"pengirim": webJIDTampil(e.Sender, e.SenderAlt, client).String(),
			"state":    state,
		})
	case *events.Presence:
		srv.siarkan(map[string]any{
			"type":   "hadir",
			"akun":   akun,
			"jid":    webJIDTampil(e.From, types.JID{}, client).String(),
			"online": !e.Unavailable,
		})
	case *events.Contact:
		if e.Action == nil {
			return
		}
		nama := e.Action.GetFullName()
		if nama == "" {
			nama = e.Action.GetFirstName()
		}
		jid := webJIDTampil(e.JID, types.JID{}, client)
		if pn := e.Action.GetPnJID(); pn != "" {
			if parsed, err := types.ParseJID(pn); err == nil && parsed.Server == types.DefaultUserServer {
				jid = parsed.ToNonAD()
			}
		}
		srv.antrekan(func() { srv.perbaruiNamaChat(akun, jid.String(), nama, false, true, true) })
	case *events.LIDContact:
		if e.Action == nil {
			return
		}
		nama := e.Action.GetFullName()
		if nama == "" {
			nama = e.Action.GetFirstName()
		}
		jid := webJIDTampil(e.JID, types.JID{}, client)
		srv.antrekan(func() { srv.perbaruiNamaChat(akun, jid.String(), nama, false, true, true) })
	case *events.PushName:
		jid := webJIDTampil(e.JID, e.JIDAlt, client)
		srv.antrekan(func() { srv.perbaruiNamaChat(akun, jid.String(), e.NewPushName, false, false, false) })
	case *events.BusinessName:
		jid := webJIDTampil(e.JID, types.JID{}, client)
		srv.antrekan(func() { srv.perbaruiNamaChat(akun, jid.String(), e.NewBusinessName, false, false, false) })
	case *events.JoinedGroup:
		jid := e.GroupInfo.JID.ToNonAD().String()
		nama := e.GroupInfo.Name
		srv.antrekan(func() { srv.perbaruiNamaChat(akun, jid, nama, true, true, true) })
	case *events.GroupInfo:
		if e.Name != nil && e.Name.Name != "" {
			jid := e.JID.ToNonAD().String()
			nama := e.Name.Name
			srv.antrekan(func() { srv.perbaruiNamaChat(akun, jid, nama, true, true, true) })
		}
	}
}

type webPesan struct {
	ID            string        `json:"id"`
	Akun          string        `json:"akun,omitempty"`
	Chat          string        `json:"chat"`
	Pengirim      string        `json:"pengirim"`
	NamaPengirim  string        `json:"nama_pengirim"`
	DariSaya      bool          `json:"dari_saya"`
	Waktu         int64         `json:"waktu"`
	Tipe          string        `json:"tipe"`
	Teks          string        `json:"teks"`
	KutipID       string        `json:"kutip_id,omitempty"`
	KutipTeks     string        `json:"kutip_teks,omitempty"`
	KutipPengirim string        `json:"kutip_pengirim,omitempty"`
	MediaMime     string        `json:"media_mime,omitempty"`
	MediaNama     string        `json:"media_nama,omitempty"`
	MediaUkuran   int64         `json:"media_ukuran,omitempty"`
	MediaAda      bool          `json:"media_ada,omitempty"`
	MediaThumb    bool          `json:"media_thumb,omitempty"`
	Status        string        `json:"status,omitempty"`
	Disebut       []webDisebut  `json:"disebut,omitempty"`
	StatusRef     *webStatusRef `json:"status_ref,omitempty"`
	Dihapus       bool          `json:"dihapus,omitempty"`
	HapusID       string        `json:"-"`
}

type webStatusRef struct {
	ID       string `json:"id"`
	Pengirim string `json:"pengirim"`
	Nama     string `json:"nama,omitempty"`
	Tipe     string `json:"tipe,omitempty"`
	Teks     string `json:"teks,omitempty"`
	Latar    uint32 `json:"latar,omitempty"`
	Ada      bool   `json:"ada"`
}

type webDisebut struct {
	Token string `json:"token"`
	JID   string `json:"jid"`
	Nama  string `json:"nama,omitempty"`
}

func webFieldMentah(m proto.Message, nomor protoreflect.FieldNumber) []byte {
	if m == nil {
		return nil
	}
	r := m.ProtoReflect()
	if fd := r.Descriptor().Fields().ByNumber(nomor); fd != nil {
		if !r.Has(fd) {
			return nil
		}
		v := r.Get(fd)
		switch fd.Kind() {
		case protoreflect.MessageKind, protoreflect.GroupKind:
			blob, err := proto.Marshal(v.Message().Interface())
			if err != nil {
				return nil
			}
			return blob
		case protoreflect.BytesKind:
			return v.Bytes()
		default:
			return nil
		}
	}
	sisa := []byte(r.GetUnknown())
	for len(sisa) > 0 {
		n, tipeKawat, nTag := protowire.ConsumeTag(sisa)
		if nTag < 0 {
			return nil
		}
		sisa = sisa[nTag:]
		if tipeKawat == protowire.BytesType {
			isi, nIsi := protowire.ConsumeBytes(sisa)
			if nIsi < 0 {
				return nil
			}
			if n == nomor {
				return isi
			}
			sisa = sisa[nIsi:]
			continue
		}
		nLewat := protowire.ConsumeFieldValue(n, tipeKawat, sisa)
		if nLewat < 0 {
			return nil
		}
		sisa = sisa[nLewat:]
	}
	return nil
}

func webBungkusField(m *waE2E.Message, nomor protoreflect.FieldNumber) *waE2E.Message {
	mentah := webFieldMentah(m, nomor)
	if len(mentah) == 0 {
		return nil
	}
	fp := &waE2E.FutureProofMessage{}
	if err := proto.Unmarshal(mentah, fp); err != nil {
		return nil
	}
	return fp.GetMessage()
}

func webBungkusAudioStiker(m *waE2E.Message) *waE2E.Message {
	mentah := webFieldMentah(m, 134)
	if len(mentah) == 0 {
		return nil
	}
	fp := &waE2E.FutureProofMessage{}
	if err := proto.Unmarshal(mentah, fp); err != nil {
		return nil
	}
	return fp.GetMessage()
}

func webAudioStiker(sm *waE2E.StickerMessage) *waE2E.AudioMessage {
	mentah := webFieldMentah(sm, 26)
	if len(mentah) == 0 {
		return nil
	}
	am := &waE2E.AudioMessage{}
	if err := proto.Unmarshal(mentah, am); err != nil {
		return nil
	}
	if am.GetURL() == "" && am.GetDirectPath() == "" {
		return nil
	}
	return am
}

func webInfoMedia(m *waE2E.Message) (int64, []byte) {
	if m == nil {
		return 0, nil
	}
	m = webBukaBungkus(m)
	if m == nil {
		return 0, nil
	}
	switch {
	case m.GetImageMessage() != nil:
		im := m.GetImageMessage()
		return int64(im.GetFileLength()), im.GetJPEGThumbnail()
	case m.GetVideoMessage() != nil:
		vm := m.GetVideoMessage()
		return int64(vm.GetFileLength()), vm.GetJPEGThumbnail()
	case m.GetPtvMessage() != nil:
		vm := m.GetPtvMessage()
		return int64(vm.GetFileLength()), vm.GetJPEGThumbnail()
	case m.GetAudioMessage() != nil:
		return int64(m.GetAudioMessage().GetFileLength()), nil
	case m.GetDocumentMessage() != nil:
		dm := m.GetDocumentMessage()
		return int64(dm.GetFileLength()), dm.GetJPEGThumbnail()
	case m.GetStickerMessage() != nil:
		sm := m.GetStickerMessage()
		return int64(sm.GetFileLength()), sm.GetPngThumbnail()
	}
	return 0, nil
}

func (srv *webServer) berkasMediaCache(akun, chat, id, mime string, bagianAudio bool) string {
	akhiran := ""
	if bagianAudio {
		akhiran = "_audio"
		mime = "audio/ogg; codecs=opus"
	}
	return filepath.Join(srv.dirCache("media"), namaFileAman(akun)+"_"+namaFileAman(chat)+"_"+namaFileAman(id)+akhiran+ekstensiMime(mime))
}

func (srv *webServer) lengkapiMediaPesan(akun string, p *webPesan, blob []byte) {
	if p == nil {
		return
	}
	switch p.Tipe {
	case "image", "video", "audio", "document", "sticker", "sticker_audio":
	default:
		return
	}
	if len(blob) > 0 {
		var m waE2E.Message
		if proto.Unmarshal(blob, &m) == nil {
			ukuran, thumb := webInfoMedia(&m)
			if ukuran > 0 {
				p.MediaUkuran = ukuran
			}
			p.MediaThumb = len(thumb) > 0
		}
	}
	if _, err := os.Stat(srv.berkasMediaCache(akun, p.Chat, p.ID, p.MediaMime, false)); err == nil {
		p.MediaAda = true
	}
}

func (srv *webServer) lengkapiMediaStatus(akun string, st *webStatus, blob []byte) {
	if st == nil {
		return
	}
	switch st.Tipe {
	case "image", "video", "audio":
	default:
		return
	}
	if len(blob) > 0 {
		var m waE2E.Message
		if proto.Unmarshal(blob, &m) == nil {
			ukuran, thumb := webInfoMedia(&m)
			if ukuran > 0 {
				st.MediaUkuran = ukuran
			}
			st.MediaThumb = len(thumb) > 0
		}
	}
	if _, err := os.Stat(srv.berkasMediaCache(akun, types.StatusBroadcastJID.String(), st.ID, st.MediaMime, false)); err == nil {
		st.MediaAda = true
	}
}

func webBukaBungkus(m *waE2E.Message) *waE2E.Message {
	for m != nil {
		if dalam := webBungkusAudioStiker(m); dalam != nil {
			m = dalam
			continue
		}
		if dalam := webBungkusField(m, 117); dalam != nil {
			m = dalam
			continue
		}
		switch {
		case m.GetDeviceSentMessage() != nil:
			m = m.GetDeviceSentMessage().GetMessage()
		case m.GetEphemeralMessage() != nil:
			m = m.GetEphemeralMessage().GetMessage()
		case m.GetViewOnceMessage() != nil:
			m = m.GetViewOnceMessage().GetMessage()
		case m.GetViewOnceMessageV2() != nil:
			m = m.GetViewOnceMessageV2().GetMessage()
		case m.GetViewOnceMessageV2Extension() != nil:
			m = m.GetViewOnceMessageV2Extension().GetMessage()
		case m.GetDocumentWithCaptionMessage() != nil:
			m = m.GetDocumentWithCaptionMessage().GetMessage()
		case m.GetEditedMessage() != nil:
			m = m.GetEditedMessage().GetMessage()
		case m.GetGroupMentionedMessage() != nil:
			m = m.GetGroupMentionedMessage().GetMessage()
		case m.GetStatusMentionMessage() != nil:
			m = m.GetStatusMentionMessage().GetMessage()
		case m.GetGroupStatusMentionMessage() != nil:
			m = m.GetGroupStatusMentionMessage().GetMessage()
		case m.GetAssociatedChildMessage() != nil:
			m = m.GetAssociatedChildMessage().GetMessage()
		case m.GetBotForwardedMessage() != nil:
			m = m.GetBotForwardedMessage().GetMessage()
		case m.GetBotInvokeMessage() != nil:
			m = m.GetBotInvokeMessage().GetMessage()
		case m.GetSpoilerMessage() != nil:
			m = m.GetSpoilerMessage().GetMessage()
		case m.GetLottieStickerMessage() != nil:
			m = m.GetLottieStickerMessage().GetMessage()
		case m.GetPollCreationMessageV4() != nil:
			m = m.GetPollCreationMessageV4().GetMessage()
		case m.GetPollCreationOptionImageMessage() != nil:
			m = m.GetPollCreationOptionImageMessage().GetMessage()
		case m.GetQuestionMessage() != nil:
			m = m.GetQuestionMessage().GetMessage()
		case m.GetQuestionReplyMessage() != nil:
			m = m.GetQuestionReplyMessage().GetMessage()
		case m.GetGroupStatusMessage() != nil:
			m = m.GetGroupStatusMessage().GetMessage()
		case m.GetGroupStatusMessageV2() != nil:
			m = m.GetGroupStatusMessageV2().GetMessage()
		case m.GetStatusAddYours() != nil:
			m = m.GetStatusAddYours().GetMessage()
		case m.GetEventCoverImage() != nil:
			m = m.GetEventCoverImage().GetMessage()
		case m.GetLimitSharingMessage() != nil:
			m = m.GetLimitSharingMessage().GetMessage()
		case m.GetBotTaskMessage() != nil:
			m = m.GetBotTaskMessage().GetMessage()
		case m.GetNewsletterAdminProfileMessage() != nil:
			m = m.GetNewsletterAdminProfileMessage().GetMessage()
		case m.GetNewsletterAdminProfileStatusMessage() != nil:
			m = m.GetNewsletterAdminProfileStatusMessage().GetMessage()
		default:
			return m
		}
	}
	return m
}

func webTeksKutipan(m *waE2E.Message) string {
	m = webBukaBungkus(m)
	if m == nil {
		return ""
	}
	switch {
	case m.GetConversation() != "":
		return m.GetConversation()
	case m.GetExtendedTextMessage() != nil:
		return m.GetExtendedTextMessage().GetText()
	case m.GetImageMessage() != nil:
		if c := m.GetImageMessage().GetCaption(); c != "" {
			return c
		}
		return "📷 Foto"
	case m.GetVideoMessage() != nil:
		if c := m.GetVideoMessage().GetCaption(); c != "" {
			return c
		}
		return "🎥 Video"
	case m.GetAudioMessage() != nil:
		return "🎤 Pesan suara"
	case m.GetDocumentMessage() != nil:
		return "📄 " + m.GetDocumentMessage().GetFileName()
	case m.GetStickerMessage() != nil:
		if webAudioStiker(m.GetStickerMessage()) != nil {
			return "Stiker bersuara"
		}
		return "Stiker"
	default:
		return "Pesan"
	}
}

func webIsiKutipan(p *webPesan, ci *waE2E.ContextInfo, client *whatsmeow.Client) {
	if ci == nil {
		return
	}
	p.KutipID = ci.GetStanzaID()
	p.KutipPengirim = webJIDTampilStr(ci.GetParticipant(), client)
	if q := ci.GetQuotedMessage(); q != nil {
		p.KutipTeks = webTeksKutipan(q)
	}
	for _, mentah := range ci.GetMentionedJID() {
		jid, err := types.ParseJID(mentah)
		if err != nil || jid.User == "" {
			continue
		}
		p.Disebut = append(p.Disebut, webDisebut{
			Token: jid.User,
			JID:   webJIDTampil(jid, types.JID{}, client).String(),
		})
	}
}

func webContextInfo(m *waE2E.Message) *waE2E.ContextInfo {
	switch {
	case m.GetExtendedTextMessage() != nil:
		return m.GetExtendedTextMessage().GetContextInfo()
	case m.GetImageMessage() != nil:
		return m.GetImageMessage().GetContextInfo()
	case m.GetVideoMessage() != nil:
		return m.GetVideoMessage().GetContextInfo()
	case m.GetAudioMessage() != nil:
		return m.GetAudioMessage().GetContextInfo()
	case m.GetDocumentMessage() != nil:
		return m.GetDocumentMessage().GetContextInfo()
	case m.GetStickerMessage() != nil:
		return m.GetStickerMessage().GetContextInfo()
	case m.GetLocationMessage() != nil:
		return m.GetLocationMessage().GetContextInfo()
	case m.GetPtvMessage() != nil:
		return m.GetPtvMessage().GetContextInfo()
	case m.GetButtonsMessage() != nil:
		return m.GetButtonsMessage().GetContextInfo()
	case m.GetListMessage() != nil:
		return m.GetListMessage().GetContextInfo()
	case m.GetInteractiveMessage() != nil:
		return m.GetInteractiveMessage().GetContextInfo()
	}
	return nil
}

func (srv *webServer) namaKontak(akun, jid string) string {
	var nama string
	srv.db.QueryRow(`SELECT nama FROM chats WHERE akun = ? AND jid = ? AND nama != ''`, akun, jid).Scan(&nama)
	if nama != "" {
		return nama
	}
	srv.db.QueryRow(`SELECT nama_pengirim FROM messages WHERE akun = ? AND pengirim_jid = ? AND nama_pengirim != '' ORDER BY waktu DESC LIMIT 1`, akun, jid).Scan(&nama)
	return nama
}

func (srv *webServer) lengkapiDisebut(akun string, p *webPesan) {
	for i := range p.Disebut {
		if p.Disebut[i].Nama == "" {
			p.Disebut[i].Nama = srv.namaKontak(akun, p.Disebut[i].JID)
		}
	}
}

func (srv *webServer) lengkapiStatusRef(akun string, p *webPesan) {
	if p == nil || p.StatusRef == nil || p.StatusRef.ID == "" {
		return
	}
	var pengirim, nama, tipe, teks string
	var latar uint32
	err := srv.db.QueryRow(`SELECT pengirim_jid, nama, tipe, teks, latar FROM status WHERE akun = ? AND id = ? LIMIT 1`, akun, p.StatusRef.ID).Scan(&pengirim, &nama, &tipe, &teks, &latar)
	if err != nil {
		if p.StatusRef.Nama == "" {
			p.StatusRef.Nama = p.NamaPengirim
		}
		return
	}
	p.StatusRef.Pengirim = pengirim
	if nama != "" {
		p.StatusRef.Nama = nama
	}
	p.StatusRef.Tipe = tipe
	p.StatusRef.Teks = teks
	p.StatusRef.Latar = latar
	p.StatusRef.Ada = true
}

func webDurasiSingkat(d time.Duration) string {
	if d >= 24*time.Hour {
		return fmt.Sprintf("%d hari", int(d.Hours())/24)
	}
	if d >= time.Hour {
		return fmt.Sprintf("%d jam", int(d.Hours()))
	}
	return fmt.Sprintf("%d menit", int(d.Minutes()))
}

func webTeksMentah(m *waE2E.Message, nomor int) string {
	mentah := webFieldMentah(m, protowire.Number(nomor))
	var hasil []string
	var jalan func(b []byte, dalam int)
	jalan = func(b []byte, dalam int) {
		if dalam > 6 {
			return
		}
		for len(b) > 0 {
			n, tipeKawat, nTag := protowire.ConsumeTag(b)
			if nTag < 0 {
				return
			}
			b = b[nTag:]
			if tipeKawat != protowire.BytesType {
				nLewat := protowire.ConsumeFieldValue(n, tipeKawat, b)
				if nLewat < 0 {
					return
				}
				b = b[nLewat:]
				continue
			}
			v, nNilai := protowire.ConsumeBytes(b)
			if nNilai < 0 {
				return
			}
			b = b[nNilai:]
			if len(v) >= 2 && utf8.Valid(v) && !strings.ContainsAny(string(v), "\x00\x01\x02\x03\x04\x05\x06\x07\x08") {
				teks := strings.TrimSpace(string(v))
				if len(teks) >= 2 && strings.ContainsAny(teks, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") {
					hasil = append(hasil, teks)
					continue
				}
			}
			jalan(v, dalam+1)
		}
	}
	jalan(mentah, 0)
	return strings.Join(hasil, "\n")
}

func webNamaTampilPesan(p *webPesan) string {
	if p.DariSaya {
		return "Anda"
	}
	if p.NamaPengirim != "" {
		return p.NamaPengirim
	}
	return "+" + strings.Split(strings.Split(p.Pengirim, "@")[0], ":")[0]
}

func webTeksPolling(nama string, opsi []string) string {
	baris := []string{"📊 " + nama}
	for _, o := range opsi {
		if o != "" {
			baris = append(baris, "• "+o)
		}
	}
	return strings.Join(baris, "\n")
}

func webPesanKosong(m *waE2E.Message) bool {
	if m == nil {
		return true
	}
	kosong := true
	m.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.Name() != "messageContextInfo" && !(fd.Name() == "conversation" && v.String() == "") {
			kosong = false
			return false
		}
		return true
	})
	return kosong
}

func webLabelTidakDidukung(m *waE2E.Message) string {
	nama := map[protoreflect.Name]string{
		"sendPaymentMessage": "pembayaran", "requestPaymentMessage": "permintaan pembayaran",
		"invoiceMessage": "tagihan", "paymentInviteMessage": "undangan pembayaran",
		"callLogMesssage": "log panggilan", "scheduledCallCreationMessage": "panggilan terjadwal",
		"newsletterAdminInviteMessage": "undangan admin saluran", "musicMessage": "musik",
		"commentMessage": "komentar", "eventInviteMessage": "undangan acara",
		"pollCreationMessageV5": "polling", "pollCreationMessageV6": "polling",
		"groupRootKeyShare": "kunci grup", "rootSecretDistributeMessage": "kunci enkripsi",
		"statusNotificationMessage": "notifikasi status", "botPlatformRegistrationSuccessMessage": "registrasi bot",
	}
	hasil := "Pesan tidak didukung di web"
	m.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.Name() == "messageContextInfo" {
			return true
		}
		if label, ok := nama[fd.Name()]; ok {
			hasil = "Pesan " + label + " tidak didukung di web"
		} else {
			hasil = "Pesan " + string(fd.Name()) + " tidak didukung di web"
		}
		return false
	})
	return hasil
}

func webParamStub(param string) string {
	param = strings.Split(param, "@")[0]
	param = strings.Split(param, ":")[0]
	angka := param != ""
	for _, r := range param {
		if r < '0' || r > '9' {
			angka = false
		}
	}
	if angka {
		return "+" + param
	}
	return param
}

func webLabelStub(tipe waWeb.WebMessageInfo_StubType, params []string) (string, string) {
	param := ""
	if len(params) > 0 {
		param = webParamStub(params[0])
	}
	switch tipe {
	case waWeb.WebMessageInfo_REVOKE, waWeb.WebMessageInfo_ADMIN_REVOKE:
		return "sembunyi", ""
	case waWeb.WebMessageInfo_CIPHERTEXT, waWeb.WebMessageInfo_PAYMENT_CIPHERTEXT:
		return "placeholder", "Menunggu pesan…"
	case waWeb.WebMessageInfo_FUTUREPROOF, waWeb.WebMessageInfo_PAYMENT_FUTUREPROOF:
		return "lainnya", "Pesan versi baru tidak didukung di web"
	case waWeb.WebMessageInfo_GROUP_CREATE, waWeb.WebMessageInfo_GROUP_CREATING:
		return "system", "Grup dibuat"
	case waWeb.WebMessageInfo_GROUP_CHANGE_SUBJECT:
		return "system", strings.TrimSpace("Nama grup diubah menjadi " + param)
	case waWeb.WebMessageInfo_GROUP_CHANGE_ICON:
		return "system", "Ikon grup diubah"
	case waWeb.WebMessageInfo_GROUP_CHANGE_INVITE_LINK:
		return "system", "Tautan undangan grup diubah"
	case waWeb.WebMessageInfo_GROUP_CHANGE_DESCRIPTION:
		return "system", "Deskripsi grup diubah"
	case waWeb.WebMessageInfo_GROUP_CHANGE_RESTRICT:
		return "system", "Pengaturan edit info grup diubah"
	case waWeb.WebMessageInfo_GROUP_CHANGE_ANNOUNCE:
		return "system", "Pengaturan kirim pesan grup diubah"
	case waWeb.WebMessageInfo_GROUP_PARTICIPANT_ADD, waWeb.WebMessageInfo_GROUP_PARTICIPANT_ACCEPT, waWeb.WebMessageInfo_GROUP_PARTICIPANT_LINKED_GROUP_JOIN:
		return "system", strings.TrimSpace(param + " bergabung ke grup")
	case waWeb.WebMessageInfo_GROUP_PARTICIPANT_REMOVE:
		return "system", strings.TrimSpace(param + " dikeluarkan dari grup")
	case waWeb.WebMessageInfo_GROUP_PARTICIPANT_PROMOTE:
		return "system", strings.TrimSpace(param + " dijadikan admin grup")
	case waWeb.WebMessageInfo_GROUP_PARTICIPANT_DEMOTE:
		return "system", strings.TrimSpace(param + " bukan admin grup lagi")
	case waWeb.WebMessageInfo_GROUP_PARTICIPANT_INVITE:
		return "system", strings.TrimSpace(param + " diundang ke grup")
	case waWeb.WebMessageInfo_GROUP_PARTICIPANT_LEAVE:
		return "system", strings.TrimSpace(param + " keluar dari grup")
	case waWeb.WebMessageInfo_GROUP_PARTICIPANT_CHANGE_NUMBER, waWeb.WebMessageInfo_INDIVIDUAL_CHANGE_NUMBER:
		return "system", "Nomor telepon berubah"
	case waWeb.WebMessageInfo_CALL_MISSED_VOICE, waWeb.WebMessageInfo_CALL_MISSED_GROUP_VOICE:
		return "system", "📞 Panggilan suara tak terjawab"
	case waWeb.WebMessageInfo_CALL_MISSED_VIDEO, waWeb.WebMessageInfo_CALL_MISSED_GROUP_VIDEO:
		return "system", "📹 Panggilan video tak terjawab"
	case waWeb.WebMessageInfo_E2E_ENCRYPTED, waWeb.WebMessageInfo_E2E_ENCRYPTED_NOW:
		return "system", "🔒 Pesan terenkripsi ujung-ke-ujung"
	case waWeb.WebMessageInfo_E2E_IDENTITY_CHANGED, waWeb.WebMessageInfo_E2E_DEVICE_CHANGED:
		return "system", "🔒 Kode keamanan berubah"
	case waWeb.WebMessageInfo_CHANGE_EPHEMERAL_SETTING, waWeb.WebMessageInfo_DISAPPEARING_MODE:
		return "system", "Pengaturan pesan sementara diubah"
	case waWeb.WebMessageInfo_VIEWED_ONCE:
		return "system", "Pesan sekali lihat dibuka"
	case waWeb.WebMessageInfo_BLOCK_CONTACT:
		return "system", "Kontak diblokir"
	case waWeb.WebMessageInfo_COMMUNITY_CREATE:
		return "system", "Komunitas dibuat"
	case waWeb.WebMessageInfo_GROUP_DELETE:
		return "system", "Grup dihapus"
	default:
		return "sembunyi", ""
	}
}

func webFormatJumlah(mataUang string, jumlah1000 uint64) string {
	if jumlah1000 == 0 {
		return ""
	}
	teks := fmt.Sprintf("%d", jumlah1000/1000)
	if sisa := jumlah1000 % 1000; sisa != 0 {
		teks += fmt.Sprintf(".%03d", sisa)
		teks = strings.TrimRight(teks, "0")
	}
	return strings.TrimSpace(mataUang + " " + teks)
}

func webEkstrak(e *events.Message, client *whatsmeow.Client) (*webPesan, []byte) {
	info := e.Info
	chatAlt := info.RecipientAlt
	if !info.IsFromMe && info.Chat.User == info.Sender.User {
		chatAlt = info.SenderAlt
	}
	p := &webPesan{
		ID:           string(info.ID),
		Chat:         webJIDTampil(info.Chat, chatAlt, client).String(),
		Pengirim:     webJIDTampil(info.Sender, info.SenderAlt, client).String(),
		NamaPengirim: info.PushName,
		DariSaya:     info.IsFromMe,
		Waktu:        info.Timestamp.UnixMilli(),
		Tipe:         "lainnya",
	}
	if p.DariSaya {
		p.Status = "terkirim"
	}
	m := webBukaBungkus(e.Message)
	if e.SourceWebMsg != nil && e.SourceWebMsg.GetMessageStubType() != waWeb.WebMessageInfo_UNKNOWN && webPesanKosong(m) {
		p.Tipe, p.Teks = webLabelStub(e.SourceWebMsg.GetMessageStubType(), e.SourceWebMsg.GetMessageStubParameters())
		return p, nil
	}
	if m == nil {
		p.Tipe = "placeholder"
		p.Teks = "Menunggu pesan…"
		return p, nil
	}
	blob, _ := proto.Marshal(m)
	switch {
	case m.GetConversation() != "":
		p.Tipe = "text"
		p.Teks = m.GetConversation()
	case m.GetExtendedTextMessage() != nil:
		et := m.GetExtendedTextMessage()
		p.Tipe = "text"
		p.Teks = et.GetText()
		webIsiKutipan(p, et.GetContextInfo(), client)
	case m.GetImageMessage() != nil:
		im := m.GetImageMessage()
		p.Tipe = "image"
		p.Teks = im.GetCaption()
		p.MediaMime = im.GetMimetype()
		webIsiKutipan(p, im.GetContextInfo(), client)
	case m.GetVideoMessage() != nil:
		vm := m.GetVideoMessage()
		p.Tipe = "video"
		p.Teks = vm.GetCaption()
		p.MediaMime = vm.GetMimetype()
		webIsiKutipan(p, vm.GetContextInfo(), client)
	case m.GetAudioMessage() != nil:
		am := m.GetAudioMessage()
		p.Tipe = "audio"
		p.MediaMime = am.GetMimetype()
		webIsiKutipan(p, am.GetContextInfo(), client)
	case m.GetDocumentMessage() != nil:
		dm := m.GetDocumentMessage()
		p.Tipe = "document"
		p.Teks = dm.GetCaption()
		p.MediaMime = dm.GetMimetype()
		p.MediaNama = dm.GetFileName()
		webIsiKutipan(p, dm.GetContextInfo(), client)
	case m.GetStickerMessage() != nil:
		sm := m.GetStickerMessage()
		p.Tipe = "sticker"
		if webAudioStiker(sm) != nil {
			p.Tipe = "sticker_audio"
		}
		p.MediaMime = sm.GetMimetype()
		webIsiKutipan(p, sm.GetContextInfo(), client)
	case m.GetReactionMessage() != nil:
		rm := m.GetReactionMessage()
		p.Tipe = "reaction"
		p.Teks = rm.GetText()
		if rm.GetKey() != nil {
			p.KutipID = rm.GetKey().GetID()
		}
	case m.GetLocationMessage() != nil:
		lm := m.GetLocationMessage()
		p.Tipe = "location"
		p.Teks = strings.TrimSpace(lm.GetName() + " " + lm.GetAddress())
		if p.Teks == "" {
			p.Teks = fmt.Sprintf("%f,%f", lm.GetDegreesLatitude(), lm.GetDegreesLongitude())
		}
		webIsiKutipan(p, lm.GetContextInfo(), client)
	case m.GetContactMessage() != nil:
		cm := m.GetContactMessage()
		p.Tipe = "contact"
		p.Teks = cm.GetDisplayName()
		for _, baris := range strings.Split(cm.GetVcard(), "\n") {
			if strings.HasPrefix(strings.ToUpper(baris), "TEL") {
				if i := strings.LastIndex(baris, ":"); i >= 0 {
					p.Teks = strings.TrimSpace(p.Teks + "\n" + strings.TrimSpace(baris[i+1:]))
				}
				break
			}
		}
	case m.GetContactsArrayMessage() != nil:
		p.Tipe = "contact"
		p.Teks = m.GetContactsArrayMessage().GetDisplayName()
	case m.GetPollCreationMessage() != nil:
		pc := m.GetPollCreationMessage()
		p.Tipe = "poll"
		var opsi []string
		for _, o := range pc.GetOptions() {
			opsi = append(opsi, o.GetOptionName())
		}
		p.Teks = webTeksPolling(pc.GetName(), opsi)
	case m.GetPollCreationMessageV2() != nil:
		pc := m.GetPollCreationMessageV2()
		p.Tipe = "poll"
		var opsi []string
		for _, o := range pc.GetOptions() {
			opsi = append(opsi, o.GetOptionName())
		}
		p.Teks = webTeksPolling(pc.GetName(), opsi)
	case m.GetPollCreationMessageV3() != nil:
		pc := m.GetPollCreationMessageV3()
		p.Tipe = "poll"
		var opsi []string
		for _, o := range pc.GetOptions() {
			opsi = append(opsi, o.GetOptionName())
		}
		p.Teks = webTeksPolling(pc.GetName(), opsi)
	case m.GetPtvMessage() != nil:
		vm := m.GetPtvMessage()
		p.Tipe = "video"
		p.Teks = vm.GetCaption()
		p.MediaMime = vm.GetMimetype()
		webIsiKutipan(p, vm.GetContextInfo(), client)
	case m.GetButtonsMessage() != nil:
		p.Tipe = "text"
		p.Teks = m.GetButtonsMessage().GetContentText()
		webIsiKutipan(p, m.GetButtonsMessage().GetContextInfo(), client)
	case m.GetListMessage() != nil:
		lm := m.GetListMessage()
		p.Tipe = "text"
		p.Teks = strings.TrimSpace(lm.GetTitle() + "\n" + lm.GetDescription())
		webIsiKutipan(p, lm.GetContextInfo(), client)
	case m.GetInteractiveMessage() != nil:
		p.Tipe = "text"
		if b := m.GetInteractiveMessage().GetBody(); b != nil {
			p.Teks = b.GetText()
		}
		webIsiKutipan(p, m.GetInteractiveMessage().GetContextInfo(), client)
	case m.GetSenderKeyDistributionMessage() != nil:
		p.Tipe = "sembunyi"
	case m.GetSecretEncryptedMessage() != nil:
		p.Tipe = "terenkripsi"
		p.Teks = "🔒 Pesan terenkripsi khusus tidak bisa ditampilkan di web"
	case m.GetEncCommentMessage() != nil:
		p.Tipe = "terenkripsi"
		p.Teks = "🔒 Komentar terenkripsi tidak bisa ditampilkan di web"
	case m.GetEncReactionMessage() != nil:
		p.Tipe = "reaction"
		p.Teks = "🔒 Reaksi terenkripsi"
	case m.GetPollUpdateMessage() != nil:
		p.Tipe = "poll_vote"
		p.Teks = "📊 " + webNamaTampilPesan(p) + " memilih di polling"
		if k := m.GetPollUpdateMessage().GetPollCreationMessageKey(); k != nil {
			p.KutipID = k.GetID()
		}
	case m.GetPinInChatMessage() != nil:
		p.Tipe = "system"
		if m.GetPinInChatMessage().GetType() == waE2E.PinInChatMessage_UNPIN_FOR_ALL {
			p.Teks = webNamaTampilPesan(p) + " melepas sematan pesan"
		} else {
			p.Teks = webNamaTampilPesan(p) + " menyematkan pesan"
		}
		if k := m.GetPinInChatMessage().GetKey(); k != nil {
			p.KutipID = k.GetID()
		}
	case m.GetKeepInChatMessage() != nil:
		p.Tipe = "system"
		p.Teks = webNamaTampilPesan(p) + " menyimpan pesan di chat"
		if k := m.GetKeepInChatMessage().GetKey(); k != nil {
			p.KutipID = k.GetID()
		}
	case m.GetMessageHistoryNotice() != nil:
		p.Tipe = "system"
		p.Teks = "Riwayat pesan dibagikan"
	case m.GetAlbumMessage() != nil:
		am := m.GetAlbumMessage()
		p.Tipe = "album"
		p.Teks = fmt.Sprintf("🖼️ Album · %d foto · %d video", am.GetExpectedImageCount(), am.GetExpectedVideoCount())
	case m.GetInteractiveResponseMessage() != nil:
		p.Tipe = "text"
		p.Teks = m.GetInteractiveResponseMessage().GetBody().GetText()
		if p.Teks == "" {
			p.Teks = "Balasan interaktif"
		}
		webIsiKutipan(p, m.GetInteractiveResponseMessage().GetContextInfo(), client)
	case m.GetButtonsResponseMessage() != nil:
		p.Tipe = "text"
		p.Teks = m.GetButtonsResponseMessage().GetSelectedDisplayText()
		webIsiKutipan(p, m.GetButtonsResponseMessage().GetContextInfo(), client)
	case m.GetListResponseMessage() != nil:
		p.Tipe = "text"
		p.Teks = m.GetListResponseMessage().GetTitle()
		webIsiKutipan(p, m.GetListResponseMessage().GetContextInfo(), client)
	case m.GetTemplateButtonReplyMessage() != nil:
		p.Tipe = "text"
		p.Teks = m.GetTemplateButtonReplyMessage().GetSelectedDisplayText()
		webIsiKutipan(p, m.GetTemplateButtonReplyMessage().GetContextInfo(), client)
	case m.GetLiveLocationMessage() != nil:
		lm := m.GetLiveLocationMessage()
		p.Tipe = "location"
		p.Teks = strings.TrimSpace("📍 Lokasi langsung " + lm.GetCaption())
		if lm.GetDegreesLatitude() != 0 || lm.GetDegreesLongitude() != 0 {
			p.Teks += fmt.Sprintf("\n%f,%f", lm.GetDegreesLatitude(), lm.GetDegreesLongitude())
		}
		webIsiKutipan(p, lm.GetContextInfo(), client)
	case m.GetGroupInviteMessage() != nil:
		gi := m.GetGroupInviteMessage()
		p.Tipe = "group_invite"
		p.Teks = strings.TrimSpace("👥 Undangan grup " + gi.GetGroupName() + "\n" + gi.GetCaption())
		webIsiKutipan(p, gi.GetContextInfo(), client)
	case m.GetEventMessage() != nil:
		ev := m.GetEventMessage()
		p.Tipe = "event"
		p.Teks = strings.TrimSpace("📅 " + ev.GetName() + "\n" + ev.GetDescription())
		webIsiKutipan(p, ev.GetContextInfo(), client)
	case m.GetOrderMessage() != nil:
		om := m.GetOrderMessage()
		p.Tipe = "order"
		p.Teks = strings.TrimSpace("🛒 Pesanan " + om.GetOrderTitle() + "\n" + om.GetMessage())
		webIsiKutipan(p, om.GetContextInfo(), client)
	case m.GetProductMessage() != nil:
		p.Tipe = "order"
		p.Teks = strings.TrimSpace("🛍️ " + m.GetProductMessage().GetBody())
		webIsiKutipan(p, m.GetProductMessage().GetContextInfo(), client)
	case m.GetStickerPackMessage() != nil:
		sp := m.GetStickerPackMessage()
		p.Tipe = "sticker_pack"
		p.Teks = strings.TrimSpace("Paket stiker " + sp.GetName() + "\n" + sp.GetCaption())
		webIsiKutipan(p, sp.GetContextInfo(), client)
	case m.GetTemplateMessage() != nil:
		p.Tipe = "text"
		if ht := m.GetTemplateMessage().GetHydratedTemplate(); ht != nil {
			p.Teks = ht.GetHydratedContentText()
		}
		if p.Teks == "" {
			p.Teks = "Pesan templat"
		}
		webIsiKutipan(p, m.GetTemplateMessage().GetContextInfo(), client)
	case m.GetRichResponseMessage() != nil:
		p.Tipe = "text"
		p.Teks = webTeksMentah(m, 97)
		if p.Teks == "" {
			p.Teks = "Respons AI"
		}
	case m.GetConditionalRevealMessage() != nil:
		p.Tipe = "terenkripsi"
		p.Teks = "🔒 Pesan bersyarat tidak bisa ditampilkan di web"
	case m.GetPlaceholderMessage() != nil:
		p.Tipe = "placeholder"
		p.Teks = "Menunggu pesan…"
	case webPesanKosong(m):
		p.Tipe = "sembunyi"
	case m.GetCommentMessage() != nil:
		cm := m.GetCommentMessage()
		p.Tipe = "text"
		p.Teks = "💬 " + webTeksKutipan(cm.GetMessage())
		if cm.GetTargetMessageKey() != nil {
			p.KutipID = cm.GetTargetMessageKey().GetID()
			p.KutipPengirim = webJIDTampilStr(cm.GetTargetMessageKey().GetParticipant(), client)
		}
	case m.GetEventInviteMessage() != nil:
		ev := m.GetEventInviteMessage()
		p.Tipe = "event"
		p.Teks = strings.TrimSpace("📅 " + ev.GetEventTitle() + "\n" + ev.GetCaption())
		if ev.GetStartTime() > 0 {
			p.Teks += "\n" + time.Unix(ev.GetStartTime(), 0).Format("02 Jan 2006 15:04")
		}
		if ev.GetIsCanceled() {
			p.Teks += "\nDibatalkan"
		}
		webIsiKutipan(p, ev.GetContextInfo(), client)
	case m.GetPollCreationMessageV5() != nil:
		pc := m.GetPollCreationMessageV5()
		p.Tipe = "poll"
		var opsi []string
		for _, o := range pc.GetOptions() {
			opsi = append(opsi, o.GetOptionName())
		}
		p.Teks = webTeksPolling(pc.GetName(), opsi)
	case m.GetPollCreationMessageV6() != nil:
		pc := m.GetPollCreationMessageV6()
		p.Tipe = "poll"
		var opsi []string
		for _, o := range pc.GetOptions() {
			opsi = append(opsi, o.GetOptionName())
		}
		p.Teks = webTeksPolling(pc.GetName(), opsi)
	case m.GetPollResultSnapshotMessage() != nil:
		pr := m.GetPollResultSnapshotMessage()
		p.Tipe = "poll"
		baris := []string{"📊 Hasil polling " + pr.GetName()}
		for _, v := range pr.GetPollVotes() {
			baris = append(baris, fmt.Sprintf("• %s — %d suara", v.GetOptionName(), v.GetOptionVoteCount()))
		}
		p.Teks = strings.Join(baris, "\n")
		webIsiKutipan(p, pr.GetContextInfo(), client)
	case m.GetPollResultSnapshotMessageV3() != nil:
		pr := m.GetPollResultSnapshotMessageV3()
		p.Tipe = "poll"
		baris := []string{"📊 Hasil polling " + pr.GetName()}
		for _, v := range pr.GetPollVotes() {
			baris = append(baris, fmt.Sprintf("• %s — %d suara", v.GetOptionName(), v.GetOptionVoteCount()))
		}
		p.Teks = strings.Join(baris, "\n")
		webIsiKutipan(p, pr.GetContextInfo(), client)
	case m.GetPollAddOptionMessage() != nil:
		p.Tipe = "system"
		p.Teks = webNamaTampilPesan(p) + " menambah opsi polling"
		if o := m.GetPollAddOptionMessage().GetAddOption(); o != nil && o.GetOptionName() != "" {
			p.Teks += ": " + o.GetOptionName()
		}
		if k := m.GetPollAddOptionMessage().GetPollCreationMessageKey(); k != nil {
			p.KutipID = k.GetID()
		}
	case m.GetRequestPaymentMessage() != nil:
		rp := m.GetRequestPaymentMessage()
		p.Tipe = "payment"
		p.Teks = strings.TrimSpace("💸 Permintaan pembayaran " + webFormatJumlah(rp.GetCurrencyCodeIso4217(), rp.GetAmount1000()))
		if rp.GetNoteMessage() != nil {
			p.Teks = strings.TrimSpace(p.Teks + "\n" + webTeksKutipan(rp.GetNoteMessage()))
		}
	case m.GetSendPaymentMessage() != nil:
		p.Tipe = "payment"
		p.Teks = "💸 Pembayaran terkirim"
		if nm := m.GetSendPaymentMessage().GetNoteMessage(); nm != nil {
			p.Teks = strings.TrimSpace(p.Teks + "\n" + webTeksKutipan(nm))
		}
	case m.GetDeclinePaymentRequestMessage() != nil:
		p.Tipe = "payment"
		p.Teks = "💸 Permintaan pembayaran ditolak"
	case m.GetCancelPaymentRequestMessage() != nil:
		p.Tipe = "payment"
		p.Teks = "💸 Permintaan pembayaran dibatalkan"
	case m.GetInvoiceMessage() != nil:
		p.Tipe = "payment"
		p.Teks = strings.TrimSpace("🧾 Tagihan\n" + m.GetInvoiceMessage().GetNote())
	case m.GetPaymentInviteMessage() != nil:
		p.Tipe = "payment"
		p.Teks = "💸 Undangan pembayaran"
	case m.GetPaymentReminderMessage() != nil:
		p.Tipe = "payment"
		p.Teks = strings.TrimSpace("💸 Pengingat pembayaran\n" + m.GetPaymentReminderMessage().GetDescription())
	case m.GetSplitPaymentMessage() != nil:
		p.Tipe = "payment"
		p.Teks = strings.TrimSpace("💸 Patungan\n" + m.GetSplitPaymentMessage().GetDescription())
	case m.GetMusicMessage() != nil:
		mu := m.GetMusicMessage()
		p.Tipe = "music"
		judul := ""
		if mu.GetEmbeddedMusic() != nil {
			judul = strings.TrimSpace(mu.GetEmbeddedMusic().GetTitle() + " — " + mu.GetEmbeddedMusic().GetAuthor())
		}
		p.Teks = strings.TrimSpace("🎵 " + judul + "\n" + mu.GetSongUri())
		webIsiKutipan(p, mu.GetContextInfo(), client)
	case m.GetNewsletterAdminInviteMessage() != nil:
		ni := m.GetNewsletterAdminInviteMessage()
		p.Tipe = "group_invite"
		p.Teks = strings.TrimSpace("📣 Undangan admin saluran " + ni.GetNewsletterName() + "\n" + ni.GetCaption())
		webIsiKutipan(p, ni.GetContextInfo(), client)
	case m.GetNewsletterFollowerInviteMessageV2() != nil:
		ni := m.GetNewsletterFollowerInviteMessageV2()
		p.Tipe = "group_invite"
		p.Teks = strings.TrimSpace("📣 Undangan saluran " + ni.GetNewsletterName() + "\n" + ni.GetCaption())
		webIsiKutipan(p, ni.GetContextInfo(), client)
	case m.GetRequestPhoneNumberMessage() != nil:
		p.Tipe = "system"
		p.Teks = webNamaTampilPesan(p) + " meminta nomor telepon"
		webIsiKutipan(p, m.GetRequestPhoneNumberMessage().GetContextInfo(), client)
	case m.GetCallLogMesssage() != nil:
		cl := m.GetCallLogMesssage()
		p.Tipe = "system"
		p.Teks = "📞 Log panggilan"
		if cl.GetIsVideo() {
			p.Teks = "📹 Log panggilan video"
		}
		if cl.GetDurationSecs() > 0 {
			p.Teks += fmt.Sprintf(" · %d detik", cl.GetDurationSecs())
		}
	case m.GetScheduledCallCreationMessage() != nil:
		p.Tipe = "system"
		p.Teks = strings.TrimSpace("📞 Panggilan terjadwal " + m.GetScheduledCallCreationMessage().GetTitle())
	case m.GetScheduledCallEditMessage() != nil:
		p.Tipe = "system"
		p.Teks = "📞 Panggilan terjadwal diubah"
	case m.GetStatusQuestionAnswerMessage() != nil:
		p.Tipe = "text"
		p.Teks = m.GetStatusQuestionAnswerMessage().GetText()
	case m.GetQuestionResponseMessage() != nil:
		p.Tipe = "text"
		p.Teks = m.GetQuestionResponseMessage().GetText()
	case m.GetStatusQuotedMessage() != nil:
		p.Tipe = "text"
		p.Teks = strings.TrimSpace("Status\n" + m.GetStatusQuotedMessage().GetText())
	case m.GetEncEventResponseMessage() != nil:
		p.Tipe = "terenkripsi"
		p.Teks = "🔒 Balasan acara terenkripsi tidak bisa ditampilkan di web"
	case m.GetProtocolMessage() != nil:
		pm := m.GetProtocolMessage()
		p.Tipe = "system"
		switch pm.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			p.Tipe = "sembunyi"
			p.Teks = ""
			if pm.GetKey() != nil {
				p.HapusID = pm.GetKey().GetID()
				p.KutipID = p.HapusID
			}
		case waE2E.ProtocolMessage_STATUS_MENTION_MESSAGE:
			p.Tipe = "status_mention"
			ref := &webStatusRef{Pengirim: p.Pengirim, Nama: p.NamaPengirim}
			if pm.GetKey() != nil {
				ref.ID = pm.GetKey().GetID()
			}
			p.StatusRef = ref
			nama := p.NamaPengirim
			if p.DariSaya {
				nama = "Anda"
			} else if nama == "" {
				nama = "+" + strings.Split(strings.Split(p.Pengirim, "@")[0], ":")[0]
			}
			p.Teks = nama + " menyebut grup ini"
		case waE2E.ProtocolMessage_EPHEMERAL_SETTING, waE2E.ProtocolMessage_EPHEMERAL_SYNC_RESPONSE:
			if pm.GetEphemeralExpiration() > 0 {
				p.Teks = "Pesan sementara aktif: " + webDurasiSingkat(time.Duration(pm.GetEphemeralExpiration())*time.Second)
			} else {
				p.Teks = "Pesan sementara dimatikan"
			}
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			p.Tipe = "text"
			if em := pm.GetEditedMessage(); em != nil {
				p.Teks = webTeksKutipan(em)
			}
			if p.Teks == "" || p.Teks == "Pesan" {
				p.Teks = "Pesan diedit"
			} else {
				p.Teks += " (diedit)"
			}
			if pm.GetKey() != nil {
				p.KutipID = pm.GetKey().GetID()
			}
		case waE2E.ProtocolMessage_GROUP_MEMBER_LABEL_CHANGE:
			p.Teks = "Label anggota grup diubah"
			if ml := pm.GetMemberLabel(); ml != nil && ml.GetLabel() != "" {
				p.Teks = webNamaTampilPesan(p) + " mengubah label anggota menjadi " + ml.GetLabel()
			}
		case waE2E.ProtocolMessage_CHAT_THEME_SETTING:
			p.Teks = "Tema chat diubah"
		case waE2E.ProtocolMessage_SHARE_PHONE_NUMBER:
			p.Teks = webNamaTampilPesan(p) + " membagikan nomor telepon"
		case waE2E.ProtocolMessage_HISTORY_SYNC_NOTIFICATION,
			waE2E.ProtocolMessage_APP_STATE_SYNC_KEY_SHARE,
			waE2E.ProtocolMessage_APP_STATE_SYNC_KEY_REQUEST,
			waE2E.ProtocolMessage_MSG_FANOUT_BACKFILL_REQUEST,
			waE2E.ProtocolMessage_INITIAL_SECURITY_NOTIFICATION_SETTING_SYNC,
			waE2E.ProtocolMessage_APP_STATE_FATAL_EXCEPTION_NOTIFICATION,
			waE2E.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_MESSAGE,
			waE2E.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_RESPONSE_MESSAGE,
			waE2E.ProtocolMessage_LID_MIGRATION_MAPPING_SYNC,
			waE2E.ProtocolMessage_AI_PSI_METADATA,
			waE2E.ProtocolMessage_AI_QUERY_FANOUT,
			waE2E.ProtocolMessage_AI_MEDIA_COLLECTION_MESSAGE,
			waE2E.ProtocolMessage_AI_METADATA_OPERATION,
			waE2E.ProtocolMessage_MARK_AS_VERIFIED_ACTION,
			waE2E.ProtocolMessage_COEX_STATE_SYNC:
			p.Tipe = "sembunyi"
			p.Teks = ""
		default:
			p.Teks = "Pesan sistem"
		}
	default:
		p.Teks = webLabelTidakDidukung(m)
	}
	if ukuran, thumb := webInfoMedia(m); ukuran > 0 || len(thumb) > 0 {
		p.MediaUkuran = ukuran
		p.MediaThumb = len(thumb) > 0
	}
	return p, blob
}

func (srv *webServer) simpanPesan(akun string, client *whatsmeow.Client, e *events.Message, dariRiwayat bool, siarkan bool) {
	if e == nil || e.Info.ID == "" {
		return
	}
	if e.Info.Chat == types.StatusBroadcastJID {
		srv.simpanStatus(akun, client, e, siarkan && !dariRiwayat)
		return
	}
	p, blob := webEkstrak(e, client)
	p.Akun = akun
	srv.lengkapiDisebut(akun, p)
	srv.lengkapiStatusRef(akun, p)
	srv.lengkapiMediaPesan(akun, p, blob)
	disebutJSON := ""
	if len(p.Disebut) > 0 {
		if b, err := json.Marshal(p.Disebut); err == nil {
			disebutJSON = string(b)
		}
	}
	grup := e.Info.IsGroup
	_, err := srv.db.Exec(`
INSERT INTO messages (akun, id, chat_jid, pengirim_jid, nama_pengirim, dari_saya, waktu, tipe, teks, kutip_id, kutip_teks, kutip_pengirim, media_mime, media_nama, status, disebut, proto)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(akun, chat_jid, id) DO UPDATE SET
	pengirim_jid = CASE WHEN excluded.pengirim_jid LIKE '%@s.whatsapp.net' THEN excluded.pengirim_jid ELSE messages.pengirim_jid END,
	kutip_pengirim = CASE WHEN excluded.kutip_pengirim LIKE '%@s.whatsapp.net' THEN excluded.kutip_pengirim ELSE messages.kutip_pengirim END,
	nama_pengirim = CASE WHEN excluded.nama_pengirim != '' THEN excluded.nama_pengirim ELSE messages.nama_pengirim END,
	tipe = CASE WHEN excluded.tipe NOT IN ('lainnya', 'placeholder') THEN excluded.tipe ELSE messages.tipe END,
	teks = CASE WHEN excluded.teks != '' AND excluded.tipe != 'placeholder' THEN excluded.teks ELSE messages.teks END,
	kutip_id = CASE WHEN excluded.kutip_id != '' THEN excluded.kutip_id ELSE messages.kutip_id END,
	kutip_teks = CASE WHEN excluded.kutip_teks != '' THEN excluded.kutip_teks ELSE messages.kutip_teks END,
	media_mime = CASE WHEN excluded.media_mime != '' THEN excluded.media_mime ELSE messages.media_mime END,
	media_nama = CASE WHEN excluded.media_nama != '' THEN excluded.media_nama ELSE messages.media_nama END,
	disebut = CASE WHEN excluded.disebut != '' THEN excluded.disebut ELSE messages.disebut END,
	proto = CASE WHEN excluded.tipe NOT IN ('lainnya', 'placeholder') THEN COALESCE(excluded.proto, messages.proto) ELSE messages.proto END
`, akun, p.ID, p.Chat, p.Pengirim, p.NamaPengirim, boolKeInt(p.DariSaya), p.Waktu, p.Tipe, p.Teks,
		p.KutipID, p.KutipTeks, p.KutipPengirim, p.MediaMime, p.MediaNama, p.Status, disebutJSON, blob)
	if err != nil {
		fmt.Println("[mywagua-web] simpan pesan gagal:", err)
		return
	}
	namaChat := ""
	if !grup && !p.DariSaya {
		namaChat = p.NamaPengirim
	}
	tambahBelum := 0
	if !dariRiwayat && !p.DariSaya && p.Tipe != "sembunyi" {
		tambahBelum = 1
	}
	srv.simpanChat(akun, p.Chat, namaChat, grup, p.Waktu, tambahBelum, -1)
	if grup {
		srv.pastikanNamaGrup(akun, p.Chat)
	}
	if p.HapusID != "" {
		srv.db.Exec(`UPDATE messages SET dihapus = 1 WHERE akun = ? AND chat_jid = ? AND id = ?`, akun, p.Chat, p.HapusID)
		if siarkan && !dariRiwayat {
			srv.siarkan(map[string]any{"type": "dihapus", "akun": akun, "chat": p.Chat, "id": p.HapusID})
		}
	}
	if siarkan && !dariRiwayat && p.Tipe != "sembunyi" {
		srv.siarkan(map[string]any{"type": "pesan", "akun": akun, "chat": p.Chat, "pesan": p})
	}
}

type webStatus struct {
	ID          string `json:"id"`
	Pengirim    string `json:"pengirim"`
	Nama        string `json:"nama"`
	DariSaya    bool   `json:"dari_saya"`
	Waktu       int64  `json:"waktu"`
	Tipe        string `json:"tipe"`
	Teks        string `json:"teks"`
	MediaMime   string `json:"media_mime,omitempty"`
	MediaUkuran int64  `json:"media_ukuran,omitempty"`
	MediaAda    bool   `json:"media_ada,omitempty"`
	MediaThumb  bool   `json:"media_thumb,omitempty"`
	Latar       uint32 `json:"latar,omitempty"`
	Dilihat     bool   `json:"dilihat"`
}

func (srv *webServer) simpanStatus(akun string, client *whatsmeow.Client, e *events.Message, siarkan bool) {
	p, blob := webEkstrak(e, client)
	if p.HapusID != "" {
		srv.db.Exec(`DELETE FROM status WHERE akun = ? AND pengirim_jid = ? AND id = ?`, akun, p.Pengirim, p.HapusID)
		if siarkan {
			srv.siarkan(map[string]any{"type": "status-hapus", "akun": akun, "pengirim": p.Pengirim, "id": p.HapusID})
		}
		return
	}
	switch p.Tipe {
	case "text", "image", "video", "audio":
	default:
		return
	}
	if p.Waktu <= time.Now().Add(-24*time.Hour).UnixMilli() {
		return
	}
	pengirim := p.Pengirim
	nama := p.NamaPengirim
	if p.DariSaya {
		pengirim = akun
	}
	if nama == "" {
		var namaChat string
		srv.db.QueryRow(`SELECT nama FROM chats WHERE akun = ? AND jid = ?`, akun, pengirim).Scan(&namaChat)
		nama = namaChat
	}
	var latar uint32
	if m := webBukaBungkus(e.Message); m != nil && m.GetExtendedTextMessage() != nil {
		latar = m.GetExtendedTextMessage().GetBackgroundArgb()
	}
	_, err := srv.db.Exec(`
INSERT INTO status (akun, id, pengirim_jid, nama, dari_saya, waktu, tipe, teks, media_mime, latar, dilihat, proto)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(akun, pengirim_jid, id) DO UPDATE SET
	nama = CASE WHEN excluded.nama != '' THEN excluded.nama ELSE status.nama END,
	tipe = excluded.tipe,
	teks = CASE WHEN excluded.teks != '' THEN excluded.teks ELSE status.teks END,
	media_mime = CASE WHEN excluded.media_mime != '' THEN excluded.media_mime ELSE status.media_mime END,
	latar = CASE WHEN excluded.latar != 0 THEN excluded.latar ELSE status.latar END,
	proto = COALESCE(excluded.proto, status.proto)
`, akun, p.ID, pengirim, nama, boolKeInt(p.DariSaya), p.Waktu, p.Tipe, p.Teks, p.MediaMime, latar, boolKeInt(p.DariSaya), blob)
	if err != nil {
		fmt.Println("[mywagua-web] simpan status gagal:", err)
		return
	}
	if siarkan {
		var dilihat int
		srv.db.QueryRow(`SELECT dilihat FROM status WHERE akun = ? AND pengirim_jid = ? AND id = ?`, akun, pengirim, p.ID).Scan(&dilihat)
		st := webStatus{
			ID: p.ID, Pengirim: pengirim, Nama: nama, DariSaya: p.DariSaya, Waktu: p.Waktu,
			Tipe: p.Tipe, Teks: p.Teks, MediaMime: p.MediaMime, Latar: latar, Dilihat: dilihat == 1,
		}
		srv.lengkapiMediaStatus(akun, &st, blob)
		srv.siarkan(map[string]any{"type": "status", "akun": akun, "status": st})
	}
}

func webCatatKirim(client *whatsmeow.Client, chat types.JID, id types.MessageID, waktu time.Time, msg *waE2E.Message) {
	defer func() { _ = recover() }()
	if client == nil || client.Store == nil || client.Store.ID == nil || id == "" || msg == nil {
		return
	}
	webGlobalMu.Lock()
	srv := webGlobal
	webGlobalMu.Unlock()
	if srv == nil {
		return
	}
	if !webAkunDiizinkan(srv.cfg.device, *client.Store.ID) {
		return
	}
	akun := client.Store.ID.ToNonAD().String()
	srv.antrekan(func() { srv.catatKirim(akun, chat, id, waktu, msg) })
}

func (srv *webServer) catatKirim(akun string, chat types.JID, id types.MessageID, waktu time.Time, msg *waE2E.Message) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Println("[mywagua-web] catat kirim panic:", r)
		}
	}()
	if id == "" || msg == nil || chat.User == "" {
		return
	}
	if chat.Server == types.NewsletterServer || (chat.Server == types.BroadcastServer && chat != types.StatusBroadcastJID) {
		return
	}
	m := webBukaBungkus(msg)
	if m == nil || m.GetProtocolMessage() != nil || m.GetEditedMessage() != nil {
		return
	}
	if waktu.IsZero() {
		waktu = time.Now()
	}
	pengirim, err := types.ParseJID(akun)
	if err != nil {
		return
	}
	srv.simpanPesan(akun, srv.ambilClient(akun), &events.Message{
		Info: types.MessageInfo{
			ID:        id,
			Timestamp: waktu,
			MessageSource: types.MessageSource{
				Chat:     chat,
				Sender:   pengirim,
				IsFromMe: true,
				IsGroup:  chat.Server == types.GroupServer,
			},
		},
		Message: msg,
	}, false, true)
}

func boolKeInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (srv *webServer) simpanChat(akun, jid, nama string, grup bool, terakhir int64, tambahBelum int, setBelum int) {
	_, err := srv.db.Exec(`
INSERT INTO chats (akun, jid, nama, grup, terakhir, belum_dibaca) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(akun, jid) DO UPDATE SET
	nama = CASE WHEN chats.nama_tersimpan = 0 AND excluded.nama != '' THEN excluded.nama ELSE chats.nama END,
	grup = excluded.grup,
	terakhir = MAX(chats.terakhir, excluded.terakhir),
	belum_dibaca = CASE WHEN ? >= 0 THEN MAX(chats.belum_dibaca, ?) ELSE chats.belum_dibaca + ? END
`, akun, jid, nama, boolKeInt(grup), terakhir, maxInt(tambahBelum, setBelum), setBelum, setBelum, tambahBelum)
	if err != nil {
		fmt.Println("[mywagua-web] simpan chat gagal:", err)
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func (srv *webServer) pastikanNamaGrup(akun, chat string) {
	kunci := akun + "|" + chat
	srv.namaGrupMu.Lock()
	if srv.namaGrup[kunci] {
		srv.namaGrupMu.Unlock()
		return
	}
	srv.namaGrup[kunci] = true
	srv.namaGrupMu.Unlock()
	go func() {
		client := srv.ambilClient(akun)
		if client == nil {
			return
		}
		jid, err := types.ParseJID(chat)
		if err != nil {
			return
		}
		ctx, batal := context.WithTimeout(context.Background(), 20*time.Second)
		defer batal()
		info, err := client.GetGroupInfo(ctx, jid)
		if err != nil || info == nil || info.Name == "" {
			return
		}
		srv.db.Exec(`UPDATE chats SET nama = ? WHERE akun = ? AND jid = ?`, info.Name, akun, chat)
		srv.siarkan(map[string]any{"type": "chat", "akun": akun, "chat": chat, "nama": info.Name})
	}()
}

func (srv *webServer) serapRiwayat(akun string, client *whatsmeow.Client, e *events.HistorySync) {
	if e == nil || e.Data == nil {
		return
	}
	for _, pn := range e.Data.GetPushnames() {
		if pn.GetID() == "" || pn.GetPushname() == "" {
			continue
		}
		jid, err := types.ParseJID(pn.GetID())
		if err != nil {
			continue
		}
		srv.simpanChat(akun, webJIDTampil(jid, types.JID{}, client).String(), pn.GetPushname(), false, 0, 0, -1)
	}
	jumlah := 0
	mentah := 0
	gagalParse := 0
	for _, conv := range e.Data.GetConversations() {
		chatStr := conv.GetID()
		jidMentah, err := types.ParseJID(chatStr)
		if err != nil {
			continue
		}
		jid := webJIDTampil(jidMentah, types.JID{}, client)
		chat := jid.String()
		grup := jid.Server == types.GroupServer
		terakhir := int64(conv.GetLastMsgTimestamp()) * 1000
		setBelum := int(conv.GetUnreadCount())
		if e.Data.GetSyncType() == waHistorySync.HistorySync_ON_DEMAND {
			setBelum = -1
		}
		if jid != types.StatusBroadcastJID {
			srv.simpanChat(akun, chat, conv.GetName(), grup, terakhir, 0, setBelum)
		}
		for _, hm := range conv.GetMessages() {
			mentah++
			evt, err := client.ParseWebMessage(jid, hm.GetMessage())
			if err != nil || evt == nil {
				gagalParse++
				continue
			}
			srv.simpanPesan(akun, client, evt, true, false)
			jumlah++
		}
		if grup && conv.GetName() == "" {
			srv.pastikanNamaGrup(akun, chat)
		}
	}
	fmt.Println("[mywagua-web] history sync terserap:", jumlah, "pesan untuk", akun, "tipe", e.Data.GetSyncType().String(), "percakapan", len(e.Data.GetConversations()), "pesan mentah", mentah, "gagal parse", gagalParse)
	srv.siarkan(map[string]any{"type": "riwayat", "akun": akun})
	if e.Data.GetSyncType() == waHistorySync.HistorySync_ON_DEMAND {
		srv.siarkan(map[string]any{"type": "sinkron", "akun": akun, "status": "selesai", "jumlah": jumlah})
	}
}

const (
	sinkronJumlahPerChat   = 50
	sinkronMaksChatSekali  = 50
	sinkronJedaAntarChat   = 250 * time.Millisecond
	sinkronCooldownAkun    = 60 * time.Second
	sinkronCooldownPerChat = 20 * time.Second
)

func webBangunPermintaanSinkron(info *types.MessageInfo, akunLID string) *waE2E.Message {
	minta := &waE2E.PeerDataOperationRequestMessage_HistorySyncOnDemandRequest{
		ChatJID:               proto.String(info.Chat.String()),
		OldestMsgID:           proto.String(string(info.ID)),
		OldestMsgFromMe:       proto.Bool(info.IsFromMe),
		OnDemandMsgCount:      proto.Int32(sinkronJumlahPerChat),
		OldestMsgTimestampMS:  proto.Int64(info.Timestamp.Unix()),
		SupportInlineResponse: proto.Bool(true),
	}
	if akunLID != "" {
		minta.AccountLid = proto.String(akunLID)
	}
	return &waE2E.Message{
		ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_MESSAGE.Enum(),
			PeerDataOperationRequestMessage: &waE2E.PeerDataOperationRequestMessage{
				PeerDataOperationRequestType: waE2E.PeerDataOperationRequestType_HISTORY_SYNC_ON_DEMAND.Enum(),
				HistorySyncOnDemandRequest:   minta,
			},
		},
	}
}

func (srv *webServer) mintaSinkronAsli(ctx context.Context, akun string, info *types.MessageInfo) error {
	client := srv.ambilClient(akun)
	if client == nil || !client.IsLoggedIn() {
		return fmt.Errorf("akun belum terhubung")
	}
	akunLID := ""
	if client.Store != nil && !client.Store.LID.IsEmpty() {
		akunLID = client.Store.LID.ToNonAD().String()
	}
	_, err := client.SendPeerMessage(ctx, webBangunPermintaanSinkron(info, akunLID))
	return err
}

func (srv *webServer) patokanSinkron(akun, chat string) (*types.MessageInfo, error) {
	jid, err := types.ParseJID(chat)
	if err != nil {
		return nil, err
	}
	var id string
	var dariSaya int
	var waktu int64
	var pengirim string
	err = srv.db.QueryRow(`SELECT id, dari_saya, waktu, COALESCE(pengirim_jid, '') FROM messages WHERE akun = ? AND chat_jid = ? AND id != '' AND tipe NOT IN ('placeholder', 'lainnya', 'system', 'reaction') ORDER BY waktu ASC LIMIT 1`, akun, chat).Scan(&id, &dariSaya, &waktu, &pengirim)
	if err != nil {
		return nil, err
	}
	info := &types.MessageInfo{ID: types.MessageID(id), Timestamp: time.UnixMilli(waktu)}
	info.Chat = jid.ToNonAD()
	info.IsFromMe = dariSaya != 0
	if pengirimJID, err := types.ParseJID(pengirim); err == nil {
		info.Sender = pengirimJID.ToNonAD()
	}
	return info, nil
}

func (srv *webServer) cekCooldownSinkron(kunci string, cooldown time.Duration) int {
	srv.sinkronMu.Lock()
	defer srv.sinkronMu.Unlock()
	if srv.sinkronTerakhir == nil {
		srv.sinkronTerakhir = map[string]time.Time{}
	}
	sisa := cooldown - time.Since(srv.sinkronTerakhir[kunci])
	if sisa > 0 {
		return int(sisa.Seconds()) + 1
	}
	srv.sinkronTerakhir[kunci] = time.Now()
	return 0
}

func (srv *webServer) tanganiSinkron(w http.ResponseWriter, r *http.Request) {
	akun := r.PathValue("akun")
	akunJID, err := types.ParseJID(akun)
	if err != nil || !webAkunDiizinkan(srv.cfg.device, akunJID) {
		tulisJSON(w, http.StatusForbidden, map[string]any{"error": "akun tidak diizinkan"})
		return
	}
	akun = akunJID.ToNonAD().String()
	var body struct {
		Chat string `json:"chat"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 65536)).Decode(&body)
	chat := strings.TrimSpace(body.Chat)
	if chat != "" {
		jid, err := types.ParseJID(chat)
		serverSah := jid.Server == types.DefaultUserServer || jid.Server == types.GroupServer || jid.Server == types.HiddenUserServer
		if err != nil || !serverSah {
			tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "chat tidak valid"})
			return
		}
		chat = jid.ToNonAD().String()
		info, err := srv.patokanSinkron(akun, chat)
		if err != nil {
			tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "chat ini belum ada pesannya di web, sinkron per chat butuh pesan patokan. Coba sinkron semua chat dulu"})
			return
		}
		if sisa := srv.cekCooldownSinkron(akun+"|"+chat, sinkronCooldownPerChat); sisa > 0 {
			tulisJSON(w, http.StatusTooManyRequests, map[string]any{"error": fmt.Sprintf("baru saja sinkron chat ini, coba lagi %d detik lagi", sisa), "cooldown_detik": sisa})
			return
		}
		ctx, batal := context.WithTimeout(r.Context(), 30*time.Second)
		defer batal()
		if err := srv.mintaSinkron(ctx, akun, info); err != nil {
			tulisJSON(w, http.StatusBadGateway, map[string]any{"error": "gagal minta sinkron ke HP utama: " + err.Error()})
			return
		}
		tulisJSON(w, http.StatusAccepted, map[string]any{"ok": true, "jumlah_chat": 1, "cooldown_detik": int(sinkronCooldownPerChat.Seconds()), "pesan": "Permintaan sinkron terkirim, pesan lama chat ini ditarik dari HP utama (HP harus online)"})
		return
	}
	baris, err := srv.db.Query(`SELECT chat_jid FROM messages WHERE akun = ? GROUP BY chat_jid ORDER BY MAX(waktu) DESC LIMIT ?`, akun, sinkronMaksChatSekali)
	if err != nil {
		tulisJSON(w, http.StatusInternalServerError, map[string]any{"error": "gagal baca daftar chat"})
		return
	}
	var chats []string
	for baris.Next() {
		var c string
		if baris.Scan(&c) == nil {
			chats = append(chats, c)
		}
	}
	baris.Close()
	if len(chats) == 0 {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "belum ada chat berpesan di web buat disinkronkan"})
		return
	}
	if sisa := srv.cekCooldownSinkron(akun, sinkronCooldownAkun); sisa > 0 {
		tulisJSON(w, http.StatusTooManyRequests, map[string]any{"error": fmt.Sprintf("baru saja sinkron, coba lagi %d detik lagi", sisa), "cooldown_detik": sisa})
		return
	}
	go func() {
		berhasil := 0
		for _, c := range chats {
			info, err := srv.patokanSinkron(akun, c)
			if err != nil {
				continue
			}
			ctx, batal := context.WithTimeout(context.Background(), 30*time.Second)
			err = srv.mintaSinkron(ctx, akun, info)
			batal()
			if err != nil {
				fmt.Println("[mywagua-web] minta sinkron gagal untuk", akun, c, err)
				continue
			}
			berhasil++
			time.Sleep(sinkronJedaAntarChat)
		}
		fmt.Println("[mywagua-web] permintaan sinkron terkirim untuk", akun, ":", berhasil, "chat")
		srv.siarkan(map[string]any{"type": "sinkron", "akun": akun, "status": "terkirim", "jumlah_chat": berhasil})
	}()
	tulisJSON(w, http.StatusAccepted, map[string]any{"ok": true, "jumlah_chat": len(chats), "cooldown_detik": int(sinkronCooldownAkun.Seconds()), "pesan": fmt.Sprintf("Permintaan sinkron %d chat terkirim, riwayat ditarik dari HP utama (HP harus online), pesan lama muncul bertahap", len(chats))})
}

func (srv *webServer) serapTanda(akun string, client *whatsmeow.Client, e *events.Receipt) {
	status := ""
	switch e.Type {
	case types.ReceiptTypeDelivered:
		status = "sampai"
	case types.ReceiptTypeRead, types.ReceiptTypePlayed:
		status = "dibaca"
	default:
		return
	}
	chatAlt := e.RecipientAlt
	if e.Chat.User == e.Sender.User {
		chatAlt = e.SenderAlt
	}
	chat := webJIDTampil(e.Chat, chatAlt, client).String()
	ids := make([]string, 0, len(e.MessageIDs))
	for _, id := range e.MessageIDs {
		ids = append(ids, string(id))
		if status == "dibaca" {
			srv.db.Exec(`UPDATE messages SET status = 'dibaca' WHERE akun = ? AND chat_jid = ? AND id = ?`, akun, chat, string(id))
		} else {
			srv.db.Exec(`UPDATE messages SET status = 'sampai' WHERE akun = ? AND chat_jid = ? AND id = ? AND status != 'dibaca'`, akun, chat, string(id))
		}
	}
	srv.siarkan(map[string]any{"type": "tanda", "akun": akun, "chat": chat, "ids": ids, "status": status})
}

func (srv *webServer) handler() http.Handler {
	mux := http.NewServeMux()
	sub, _ := fs.Sub(webuiFS, "webui")
	mux.Handle("GET /", http.FileServer(http.FS(sub)))
	mux.HandleFunc("POST /api/login", srv.tanganiLogin)
	mux.Handle("GET /api/accounts", srv.butuhToken(http.HandlerFunc(srv.tanganiAkun)))
	mux.Handle("GET /api/me", srv.butuhToken(http.HandlerFunc(srv.tanganiAkun)))
	mux.Handle("GET /api/a/{akun}/chats", srv.butuhToken(http.HandlerFunc(srv.tanganiDaftarChat)))
	mux.Handle("GET /api/a/{akun}/chats/{jid}/messages", srv.butuhToken(http.HandlerFunc(srv.tanganiPesanChat)))
	mux.Handle("POST /api/a/{akun}/chats/{jid}/send", srv.butuhToken(http.HandlerFunc(srv.tanganiKirim)))
	mux.Handle("POST /api/a/{akun}/send-media", srv.butuhToken(http.HandlerFunc(srv.tanganiKirimMedia)))
	mux.Handle("POST /api/a/{akun}/sync", srv.butuhToken(http.HandlerFunc(srv.tanganiSinkron)))
	mux.Handle("GET /api/a/{akun}/status", srv.butuhToken(http.HandlerFunc(srv.tanganiDaftarStatus)))
	mux.Handle("GET /api/a/{akun}/status/chat", srv.butuhToken(http.HandlerFunc(srv.tanganiStatusChat)))
	mux.Handle("POST /api/a/{akun}/status", srv.butuhToken(http.HandlerFunc(srv.tanganiKirimStatus)))
	mux.Handle("POST /api/a/{akun}/status/dilihat", srv.butuhToken(http.HandlerFunc(srv.tanganiStatusDilihat)))
	mux.Handle("POST /api/a/{akun}/status/tandai-semua", srv.butuhToken(http.HandlerFunc(srv.tanganiStatusTandaiSemua)))
	mux.Handle("GET /api/a/{akun}/media/{id}", srv.butuhToken(http.HandlerFunc(srv.tanganiMedia)))
	mux.Handle("GET /api/a/{akun}/avatar/{jid}", srv.butuhToken(http.HandlerFunc(srv.tanganiAvatar)))
	mux.Handle("GET /api/a/{akun}/kontak/{jid}", srv.butuhToken(http.HandlerFunc(srv.tanganiKontak)))
	mux.Handle("GET /api/a/{akun}/profil", srv.butuhToken(http.HandlerFunc(srv.tanganiProfilSaya)))
	mux.Handle("POST /api/a/{akun}/profil/foto", srv.butuhToken(http.HandlerFunc(srv.tanganiAturFotoProfil)))
	mux.Handle("POST /api/a/{akun}/profil/nama", srv.butuhToken(http.HandlerFunc(srv.tanganiAturNamaProfil)))
	mux.Handle("POST /api/a/{akun}/profil/tentang", srv.butuhToken(http.HandlerFunc(srv.tanganiAturTentangProfil)))
	mux.Handle("GET /api/a/{akun}/penyimpanan", srv.butuhToken(http.HandlerFunc(srv.tanganiPenyimpanan)))
	mux.Handle("POST /api/a/{akun}/penyimpanan/bersihkan-cache", srv.butuhToken(http.HandlerFunc(srv.tanganiBersihkanCache)))
	mux.Handle("GET /api/ws", srv.butuhToken(http.HandlerFunc(srv.tanganiWS)))
	return mux
}

func tulisJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (srv *webServer) tokenCocok(diberikan string) bool {
	if diberikan == "" || srv.cfg.token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(diberikan), []byte(srv.cfg.token)) == 1
}

func (srv *webServer) butuhToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := ""
		if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
			token = strings.TrimPrefix(h, "Bearer ")
		}
		if token == "" {
			if c, err := r.Cookie("mywagua_web_token"); err == nil {
				token = c.Value
			}
		}
		if !srv.tokenCocok(token) {
			tulisJSON(w, http.StatusUnauthorized, map[string]any{"error": "token salah"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (srv *webServer) tanganiLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "body tidak valid"})
		return
	}
	if !srv.tokenCocok(body.Token) {
		tulisJSON(w, http.StatusUnauthorized, map[string]any{"error": "token salah"})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "mywagua_web_token",
		Value:    body.Token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   30 * 24 * 3600,
	})
	tulisJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (srv *webServer) tanganiAkun(w http.ResponseWriter, r *http.Request) {
	tulisJSON(w, http.StatusOK, map[string]any{"akun": srv.daftarAkun()})
}

type webChat struct {
	JID             string    `json:"jid"`
	Nama            string    `json:"nama"`
	Grup            bool      `json:"grup"`
	Terakhir        int64     `json:"terakhir"`
	BelumDibaca     int       `json:"belum_dibaca"`
	AdaPesan        bool      `json:"ada_pesan"`
	KontakTersimpan bool      `json:"kontak_tersimpan,omitempty"`
	PesanAkhir      *webPesan `json:"pesan_akhir,omitempty"`
}

func namaCadangan(jid string) string {
	if i := strings.Index(jid, "@"); i > 0 {
		return jid[:i]
	}
	return jid
}

func (srv *webServer) tanganiDaftarChat(w http.ResponseWriter, r *http.Request) {
	akun := r.PathValue("akun")
	rows, err := srv.db.Query(`
SELECT c.jid, c.nama, c.grup, c.terakhir, c.belum_dibaca, c.nama_tersimpan,
	m.id, m.pengirim_jid, m.nama_pengirim, m.dari_saya, m.waktu, m.tipe, m.teks, m.status, m.dihapus
FROM chats c
LEFT JOIN messages m ON m.akun = c.akun AND m.chat_jid = c.jid AND m.id = (
	SELECT id FROM messages WHERE akun = c.akun AND chat_jid = c.jid AND tipe != 'sembunyi' ORDER BY waktu DESC, id DESC LIMIT 1
)
WHERE c.akun = ? AND c.jid != 'status@broadcast'
ORDER BY c.terakhir DESC, c.nama ASC
LIMIT 5000`, akun)
	if err != nil {
		tulisJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	defer rows.Close()
	chats := []webChat{}
	for rows.Next() {
		var c webChat
		var grup, namaTersimpan int
		var mid, mpengirim, mnama, mtipe, mteks, mstatus sql.NullString
		var mdari, mdihapus sql.NullInt64
		var mwaktu sql.NullInt64
		if err := rows.Scan(&c.JID, &c.Nama, &grup, &c.Terakhir, &c.BelumDibaca, &namaTersimpan,
			&mid, &mpengirim, &mnama, &mdari, &mwaktu, &mtipe, &mteks, &mstatus, &mdihapus); err != nil {
			continue
		}
		c.Grup = grup == 1
		c.KontakTersimpan = namaTersimpan == 1
		if c.Nama == "" {
			c.Nama = namaCadangan(c.JID)
		}
		c.AdaPesan = mid.Valid
		if mid.Valid {
			c.PesanAkhir = &webPesan{
				ID: mid.String, Akun: akun, Chat: c.JID, Pengirim: mpengirim.String,
				NamaPengirim: mnama.String, DariSaya: mdari.Int64 == 1,
				Waktu: mwaktu.Int64, Tipe: mtipe.String, Teks: mteks.String,
				Status: mstatus.String, Dihapus: mdihapus.Int64 == 1,
			}
		}
		chats = append(chats, c)
	}
	tulisJSON(w, http.StatusOK, map[string]any{"chats": chats})
}

func (srv *webServer) tanganiPesanChat(w http.ResponseWriter, r *http.Request) {
	akun := r.PathValue("akun")
	chat := r.PathValue("jid")
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	sebelumWaktu := int64(0)
	sebelumID := ""
	if v := r.URL.Query().Get("before_waktu"); v != "" {
		sebelumWaktu, _ = strconv.ParseInt(v, 10, 64)
		sebelumID = r.URL.Query().Get("before_id")
	}
	query := `
SELECT id, pengirim_jid, nama_pengirim, dari_saya, waktu, tipe, teks,
	kutip_id, kutip_teks, kutip_pengirim, media_mime, media_nama, status, disebut, proto, dihapus
FROM messages WHERE akun = ? AND chat_jid = ?`
	args := []any{akun, chat}
	if sebelumWaktu > 0 {
		query += ` AND (waktu < ? OR (waktu = ? AND id < ?))`
		args = append(args, sebelumWaktu, sebelumWaktu, sebelumID)
	}
	query += ` ORDER BY waktu DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := srv.db.Query(query, args...)
	if err != nil {
		tulisJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	type barisPesan struct {
		p    webPesan
		blob []byte
	}
	var mentah []barisPesan
	for rows.Next() {
		var p webPesan
		var dari int
		var disebutJSON string
		var blob []byte
		var dihapus int
		if err := rows.Scan(&p.ID, &p.Pengirim, &p.NamaPengirim, &dari, &p.Waktu, &p.Tipe, &p.Teks,
			&p.KutipID, &p.KutipTeks, &p.KutipPengirim, &p.MediaMime, &p.MediaNama, &p.Status, &disebutJSON, &blob, &dihapus); err != nil {
			continue
		}
		p.Akun = akun
		p.Chat = chat
		p.DariSaya = dari == 1
		p.Dihapus = dihapus == 1
		if disebutJSON != "" {
			json.Unmarshal([]byte(disebutJSON), &p.Disebut)
		}
		mentah = append(mentah, barisPesan{p: p, blob: blob})
	}
	rows.Close()
	pesan := []webPesan{}
	client := srv.ambilClient(akun)
	for _, b := range mentah {
		p := b.p
		if len(p.Disebut) == 0 && len(b.blob) > 0 && strings.Contains(p.Teks, "@") {
			var m waE2E.Message
			if proto.Unmarshal(b.blob, &m) == nil {
				kutipID, kutipTeks, kutipPengirim := p.KutipID, p.KutipTeks, p.KutipPengirim
				webIsiKutipan(&p, webContextInfo(webBukaBungkus(&m)), client)
				p.KutipID, p.KutipTeks, p.KutipPengirim = kutipID, kutipTeks, kutipPengirim
			}
		}
		if (p.Tipe == "system" || p.Tipe == "status_mention") && len(b.blob) > 0 {
			var m waE2E.Message
			if proto.Unmarshal(b.blob, &m) == nil {
				if pm := webBukaBungkus(&m); pm != nil && pm.GetProtocolMessage() != nil && pm.GetProtocolMessage().GetType() == waE2E.ProtocolMessage_STATUS_MENTION_MESSAGE {
					p.Tipe = "status_mention"
					ref := &webStatusRef{Pengirim: p.Pengirim, Nama: p.NamaPengirim}
					if pm.GetProtocolMessage().GetKey() != nil {
						ref.ID = pm.GetProtocolMessage().GetKey().GetID()
					}
					p.StatusRef = ref
				}
			}
		}
		srv.lengkapiDisebut(akun, &p)
		srv.lengkapiStatusRef(akun, &p)
		srv.lengkapiMediaPesan(akun, &p, b.blob)
		pesan = append(pesan, p)
	}
	for i, j := 0, len(pesan)-1; i < j; i, j = i+1, j-1 {
		pesan[i], pesan[j] = pesan[j], pesan[i]
	}
	if sebelumWaktu == 0 {
		srv.db.Exec(`UPDATE chats SET belum_dibaca = 0 WHERE akun = ? AND jid = ?`, akun, chat)
		go srv.tandaiDibaca(akun, chat)
	}
	tulisJSON(w, http.StatusOK, map[string]any{"pesan": pesan})
}

func (srv *webServer) tandaiDibaca(akun, chat string) {
	client := srv.ambilClient(akun)
	if client == nil || !client.IsLoggedIn() {
		return
	}
	jid, err := types.ParseJID(chat)
	if err != nil {
		return
	}
	rows, err := srv.db.Query(`
SELECT id, pengirim_jid FROM messages
WHERE akun = ? AND chat_jid = ? AND dari_saya = 0 ORDER BY waktu DESC, id DESC LIMIT 20`, akun, chat)
	if err != nil {
		return
	}
	perPengirim := map[string][]types.MessageID{}
	for rows.Next() {
		var id, pengirim string
		if rows.Scan(&id, &pengirim) == nil {
			perPengirim[pengirim] = append(perPengirim[pengirim], types.MessageID(id))
		}
	}
	rows.Close()
	for pengirim, ids := range perPengirim {
		pjid, err := types.ParseJID(pengirim)
		if err != nil {
			continue
		}
		ctx, batal := context.WithTimeout(context.Background(), 15*time.Second)
		client.MarkRead(ctx, ids, time.Now(), jid, pjid)
		batal()
	}
}

type webKutip struct {
	ID        string `json:"kutip_id"`
	Pengirim  string `json:"kutip_pengirim"`
	TeksKutip string `json:"kutip_teks"`
}

func (srv *webServer) bangunKonteksKutip(akun, chat string, kutip *webKutip) *waE2E.ContextInfo {
	if kutip == nil || strings.TrimSpace(kutip.ID) == "" {
		return nil
	}
	pengirim := strings.TrimSpace(kutip.Pengirim)
	var dikutip *waE2E.Message
	var blob []byte
	var pengirimSimpan, teksSimpan string
	err := srv.db.QueryRow(`SELECT pengirim_jid, teks, proto FROM messages WHERE akun = ? AND chat_jid = ? AND id = ?`,
		akun, chat, kutip.ID).Scan(&pengirimSimpan, &teksSimpan, &blob)
	if err == nil {
		if pengirim == "" {
			pengirim = pengirimSimpan
		}
		if len(blob) > 0 {
			var m waE2E.Message
			if proto.Unmarshal(blob, &m) == nil {
				dikutip = webBukaBungkus(&m)
			}
		}
		if kutip.TeksKutip == "" {
			kutip.TeksKutip = teksSimpan
		}
	}
	if dikutip == nil {
		teks := kutip.TeksKutip
		if teks == "" {
			teks = "Pesan"
		}
		dikutip = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(teks)}}
	}
	ci := &waE2E.ContextInfo{
		StanzaID:      proto.String(kutip.ID),
		QuotedMessage: dikutip,
	}
	if pengirim != "" {
		ci.Participant = proto.String(pengirim)
	}
	return ci
}

func (srv *webServer) kirimTeksAsli(ctx context.Context, akun string, jid types.JID, teks string, kutip *webKutip) (types.MessageID, time.Time, error) {
	client := srv.ambilClient(akun)
	if client == nil || !client.IsLoggedIn() {
		return "", time.Time{}, fmt.Errorf("akun belum terhubung")
	}
	resp, err := client.SendMessage(ctx, jid, &waE2E.Message{
		ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text:        proto.String(teks),
			ContextInfo: srv.bangunKonteksKutip(akun, jid.ToNonAD().String(), kutip),
		},
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return resp.ID, resp.Timestamp, nil
}

func (srv *webServer) tanganiKirim(w http.ResponseWriter, r *http.Request) {
	akun := r.PathValue("akun")
	chat := r.PathValue("jid")
	jid, err := types.ParseJID(chat)
	if err != nil {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "jid tidak valid"})
		return
	}
	var body struct {
		Teks string `json:"teks"`
		webKutip
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 65536)).Decode(&body); err != nil || strings.TrimSpace(body.Teks) == "" {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "teks kosong"})
		return
	}
	ctx, batal := context.WithTimeout(r.Context(), 30*time.Second)
	defer batal()
	id, waktu, err := srv.kirimTeks(ctx, akun, jid.ToNonAD(), body.Teks, &body.webKutip)
	if err != nil {
		tulisJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	p := &webPesan{
		ID: string(id), Akun: akun, Chat: jid.ToNonAD().String(), Pengirim: akun,
		DariSaya: true, Waktu: waktu.UnixMilli(), Tipe: "text",
		Teks: body.Teks, Status: "terkirim",
		KutipID: body.ID, KutipPengirim: body.Pengirim, KutipTeks: body.TeksKutip,
	}
	if p.Waktu == 0 {
		p.Waktu = time.Now().UnixMilli()
	}
	blob, _ := proto.Marshal(&waE2E.Message{
		ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text:        proto.String(body.Teks),
			ContextInfo: srv.bangunKonteksKutip(akun, p.Chat, &body.webKutip),
		},
	})
	srv.db.Exec(`
INSERT INTO messages (akun, id, chat_jid, pengirim_jid, nama_pengirim, dari_saya, waktu, tipe, teks, kutip_id, kutip_teks, kutip_pengirim, status, proto)
VALUES (?, ?, ?, ?, '', 1, ?, 'text', ?, ?, ?, ?, 'terkirim', ?)
ON CONFLICT(akun, chat_jid, id) DO NOTHING
`, akun, p.ID, p.Chat, p.Pengirim, p.Waktu, p.Teks, p.KutipID, p.KutipTeks, p.KutipPengirim, blob)
	srv.simpanChat(akun, p.Chat, "", jid.Server == types.GroupServer, p.Waktu, 0, -1)
	srv.siarkan(map[string]any{"type": "pesan", "akun": akun, "chat": p.Chat, "pesan": p})
	tulisJSON(w, http.StatusOK, map[string]any{"pesan": p})
}

type webMediaKirim struct {
	Nama    string
	Mime    string
	Tipe    string
	Data    []byte
	Caption string
	PTT     bool
	Durasi  uint32
	Konteks *waE2E.ContextInfo
}

const (
	batasGambar  = 16 << 20
	batasVideo   = 64 << 20
	batasAudio   = 16 << 20
	batasDokumen = 100 << 20
)

func webJenisMedia(mime string) (string, whatsmeow.MediaType, int64, string) {
	switch mime {
	case "image/jpeg", "image/png", "image/heic", "image/heif":
		return "image", whatsmeow.MediaImage, batasGambar, "gambar"
	case "video/mp4", "video/3gpp":
		return "video", whatsmeow.MediaVideo, batasVideo, "video"
	case "audio/ogg", "audio/mpeg", "audio/mp4", "audio/aac", "audio/amr", "audio/x-m4a", "audio/webm", "audio/wav", "audio/x-wav":
		return "audio", whatsmeow.MediaAudio, batasAudio, "audio"
	default:
		return "document", whatsmeow.MediaDocument, batasDokumen, "dokumen"
	}
}

func webMimeBerkas(nama, diberikan string, data []byte) string {
	m := strings.ToLower(strings.TrimSpace(strings.Split(diberikan, ";")[0]))
	if m == "" || m == "application/octet-stream" {
		if dariNama := mime.TypeByExtension(strings.ToLower(filepath.Ext(nama))); dariNama != "" {
			m = strings.ToLower(strings.Split(dariNama, ";")[0])
		}
	}
	if m == "" || m == "application/octet-stream" {
		m = strings.ToLower(strings.Split(http.DetectContentType(data), ";")[0])
	}
	if m == "audio/x-m4a" {
		m = "audio/mp4"
	}
	if m == "" {
		m = "application/octet-stream"
	}
	return m
}

func webPtrTeksJikaAda(s string) *string {
	if s == "" {
		return nil
	}
	return proto.String(s)
}

func webThumbnailJPEG(data []byte) []byte {
	gambar, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	batas := gambar.Bounds()
	lebar, tinggi := batas.Dx(), batas.Dy()
	if lebar <= 0 || tinggi <= 0 {
		return nil
	}
	const maks = 256
	skala := 1.0
	if lebar > maks || tinggi > maks {
		if lebar > tinggi {
			skala = float64(maks) / float64(lebar)
		} else {
			skala = float64(maks) / float64(tinggi)
		}
	}
	lebarBaru := int(float64(lebar) * skala)
	tinggiBaru := int(float64(tinggi) * skala)
	if lebarBaru < 1 {
		lebarBaru = 1
	}
	if tinggiBaru < 1 {
		tinggiBaru = 1
	}
	kecil := image.NewRGBA(image.Rect(0, 0, lebarBaru, tinggiBaru))
	for y := 0; y < tinggiBaru; y++ {
		for x := 0; x < lebarBaru; x++ {
			x0 := batas.Min.X + x*lebar/lebarBaru
			x1 := batas.Min.X + (x+1)*lebar/lebarBaru
			y0 := batas.Min.Y + y*tinggi/tinggiBaru
			y1 := batas.Min.Y + (y+1)*tinggi/tinggiBaru
			if x1 <= x0 {
				x1 = x0 + 1
			}
			if y1 <= y0 {
				y1 = y0 + 1
			}
			var r, g, b, n uint64
			for yy := y0; yy < y1; yy++ {
				for xx := x0; xx < x1; xx++ {
					cr, cg, cb, _ := gambar.At(xx, yy).RGBA()
					r += uint64(cr >> 8)
					g += uint64(cg >> 8)
					b += uint64(cb >> 8)
					n++
				}
			}
			kecil.SetRGBA(x, y, color.RGBA{uint8(r / n), uint8(g / n), uint8(b / n), 255})
		}
	}
	var buf bytes.Buffer
	if jpeg.Encode(&buf, kecil, &jpeg.Options{Quality: 70}) != nil {
		return nil
	}
	return buf.Bytes()
}

func webBangunPesanMedia(media webMediaKirim, resp whatsmeow.UploadResponse) *waE2E.Message {
	jejak := time.Now().Unix()
	switch media.Tipe {
	case "image":
		im := &waE2E.ImageMessage{
			URL:               proto.String(resp.URL),
			DirectPath:        proto.String(resp.DirectPath),
			Mimetype:          proto.String(media.Mime),
			Caption:           webPtrTeksJikaAda(media.Caption),
			FileSHA256:        resp.FileSHA256,
			FileEncSHA256:     resp.FileEncSHA256,
			FileLength:        proto.Uint64(resp.FileLength),
			MediaKey:          resp.MediaKey,
			MediaKeyTimestamp: proto.Int64(jejak),
		}
		if cfg, _, err := image.DecodeConfig(bytes.NewReader(media.Data)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
			im.Width = proto.Uint32(uint32(cfg.Width))
			im.Height = proto.Uint32(uint32(cfg.Height))
		}
		im.JPEGThumbnail = webThumbnailJPEG(media.Data)
		im.ContextInfo = media.Konteks
		return &waE2E.Message{ImageMessage: im}
	case "video":
		return &waE2E.Message{VideoMessage: &waE2E.VideoMessage{
			URL:               proto.String(resp.URL),
			DirectPath:        proto.String(resp.DirectPath),
			Mimetype:          proto.String(media.Mime),
			Caption:           webPtrTeksJikaAda(media.Caption),
			FileSHA256:        resp.FileSHA256,
			FileEncSHA256:     resp.FileEncSHA256,
			FileLength:        proto.Uint64(resp.FileLength),
			MediaKey:          resp.MediaKey,
			MediaKeyTimestamp: proto.Int64(jejak),
			ContextInfo:       media.Konteks,
		}}
	case "audio":
		mimeAudio := media.Mime
		if media.PTT && mimeAudio == "audio/webm" {
			mimeAudio = "audio/ogg; codecs=opus"
		}
		am := &waE2E.AudioMessage{
			URL:               proto.String(resp.URL),
			DirectPath:        proto.String(resp.DirectPath),
			Mimetype:          proto.String(mimeAudio),
			FileSHA256:        resp.FileSHA256,
			FileEncSHA256:     resp.FileEncSHA256,
			FileLength:        proto.Uint64(resp.FileLength),
			MediaKey:          resp.MediaKey,
			MediaKeyTimestamp: proto.Int64(jejak),
			PTT:               proto.Bool(media.PTT),
			ContextInfo:       media.Konteks,
		}
		if media.Durasi > 0 {
			am.Seconds = proto.Uint32(media.Durasi)
		}
		return &waE2E.Message{AudioMessage: am}
	default:
		dokumen := &waE2E.DocumentMessage{
			URL:               proto.String(resp.URL),
			DirectPath:        proto.String(resp.DirectPath),
			Mimetype:          proto.String(media.Mime),
			Title:             proto.String(media.Nama),
			FileName:          proto.String(media.Nama),
			Caption:           webPtrTeksJikaAda(media.Caption),
			FileSHA256:        resp.FileSHA256,
			FileEncSHA256:     resp.FileEncSHA256,
			FileLength:        proto.Uint64(resp.FileLength),
			MediaKey:          resp.MediaKey,
			MediaKeyTimestamp: proto.Int64(jejak),
			ContextInfo:       media.Konteks,
		}
		if media.Caption != "" {
			return &waE2E.Message{DocumentWithCaptionMessage: &waE2E.FutureProofMessage{
				Message: &waE2E.Message{DocumentMessage: dokumen},
			}}
		}
		return &waE2E.Message{DocumentMessage: dokumen}
	}
}

func (srv *webServer) kirimMediaAsli(ctx context.Context, akun string, jid types.JID, media webMediaKirim) (types.MessageID, time.Time, *waE2E.Message, error) {
	client := srv.ambilClient(akun)
	if client == nil || !client.IsLoggedIn() {
		return "", time.Time{}, nil, fmt.Errorf("akun belum terhubung")
	}
	_, jenisUpload, _, _ := webJenisMedia(media.Mime)
	resp, err := client.Upload(ctx, media.Data, jenisUpload)
	if err != nil {
		return "", time.Time{}, nil, err
	}
	msg := webBangunPesanMedia(media, resp)
	hasil, err := client.SendMessage(ctx, jid, msg)
	if err != nil {
		return "", time.Time{}, nil, err
	}
	return hasil.ID, hasil.Timestamp, msg, nil
}

func (srv *webServer) tanganiKirimMedia(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if pulih := recover(); pulih != nil {
			fmt.Println("[mywagua-web] kirim media panic:", pulih)
			tulisJSON(w, http.StatusInternalServerError, map[string]any{"error": "gagal kirim media"})
		}
	}()
	akun := r.PathValue("akun")
	akunJID, err := types.ParseJID(akun)
	if err != nil || !webAkunDiizinkan(srv.cfg.device, akunJID) {
		tulisJSON(w, http.StatusForbidden, map[string]any{"error": "akun tidak diizinkan"})
		return
	}
	akun = akunJID.ToNonAD().String()
	r.Body = http.MaxBytesReader(w, r.Body, batasDokumen+(2<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		tulisJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "berkas terlalu besar, batas dokumen 100 MB"})
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	chat := strings.TrimSpace(r.FormValue("chat"))
	jid, err := types.ParseJID(chat)
	serverSah := jid.Server == types.DefaultUserServer || jid.Server == types.GroupServer || jid.Server == types.HiddenUserServer
	penggunaAngka := jid.User != ""
	for _, r := range jid.User {
		if (r < '0' || r > '9') && r != '-' {
			penggunaAngka = false
		}
	}
	if err != nil || !serverSah || !penggunaAngka {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "chat tidak valid"})
		return
	}
	caption := strings.TrimSpace(r.FormValue("caption"))
	if len([]rune(caption)) > 1024 {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "keterangan terlalu panjang, maks 1024 karakter"})
		return
	}
	berkas, kepala, err := r.FormFile("file")
	if err != nil {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "berkas wajib diisi"})
		return
	}
	defer berkas.Close()
	data, err := io.ReadAll(io.LimitReader(berkas, batasDokumen+1))
	if err != nil {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "berkas gagal dibaca"})
		return
	}
	if len(data) == 0 {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "berkas kosong"})
		return
	}
	nama := filepath.Base(strings.TrimSpace(kepala.Filename))
	if nama == "." || nama == "/" || nama == "" {
		nama = "berkas"
	}
	mimeBerkas := webMimeBerkas(nama, kepala.Header.Get("Content-Type"), data)
	tipe, _, batas, label := webJenisMedia(mimeBerkas)
	if int64(len(data)) > batas {
		tulisJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
			"error": fmt.Sprintf("%s terlalu besar, batas %d MB", label, batas>>20),
		})
		return
	}
	if tipe == "audio" {
		caption = ""
	}
	client := srv.ambilClient(akun)
	jid = webJIDTampil(jid, types.JID{}, client)
	kutipMedia := &webKutip{
		ID:        strings.TrimSpace(r.FormValue("kutip_id")),
		Pengirim:  strings.TrimSpace(r.FormValue("kutip_pengirim")),
		TeksKutip: strings.TrimSpace(r.FormValue("kutip_teks")),
	}
	durasiMedia, _ := strconv.ParseUint(strings.TrimSpace(r.FormValue("durasi")), 10, 32)
	media := webMediaKirim{
		Nama: nama, Mime: mimeBerkas, Tipe: tipe, Data: data, Caption: caption,
		PTT:     tipe == "audio" && r.FormValue("ptt") == "1",
		Durasi:  uint32(durasiMedia),
		Konteks: srv.bangunKonteksKutip(akun, jid.ToNonAD().String(), kutipMedia),
	}
	ctx, batal := context.WithTimeout(r.Context(), 5*time.Minute)
	defer batal()
	id, waktu, msg, err := srv.kirimMedia(ctx, akun, jid.ToNonAD(), media)
	if err != nil {
		tulisJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	if waktu.IsZero() {
		waktu = time.Now()
	}
	chatTampil := jid.ToNonAD().String()
	berkasCache := filepath.Join(srv.dirCache("media"),
		namaFileAman(akun)+"_"+namaFileAman(chatTampil)+"_"+namaFileAman(string(id))+ekstensiMime(mimeBerkas))
	if err := os.WriteFile(berkasCache, data, 0o644); err != nil {
		fmt.Println("[mywagua-web] simpan cache media kiriman gagal:", err)
	}
	pengirim, _ := types.ParseJID(akun)
	evt := &events.Message{
		Info: types.MessageInfo{
			ID:        id,
			Timestamp: waktu,
			MessageSource: types.MessageSource{
				Chat:     jid.ToNonAD(),
				Sender:   pengirim,
				IsFromMe: true,
				IsGroup:  jid.Server == types.GroupServer,
			},
		},
		Message: msg,
	}
	srv.simpanPesan(akun, client, evt, false, true)
	p, _ := webEkstrak(evt, client)
	p.Akun = akun
	if p.MediaNama == "" && tipe == "document" {
		p.MediaNama = nama
	}
	tulisJSON(w, http.StatusOK, map[string]any{"pesan": p})
}

func (srv *webServer) dirCache(nama string) string {
	dir := filepath.Join(filepath.Dir(srv.cfg.dbPath), nama)
	os.MkdirAll(dir, 0o755)
	return dir
}

func namaFileAman(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, s)
}

func ekstensiMime(mime string) string {
	switch {
	case strings.Contains(mime, "jpeg"):
		return ".jpg"
	case strings.Contains(mime, "png"):
		return ".png"
	case strings.Contains(mime, "webp"):
		return ".webp"
	case strings.Contains(mime, "mp4"):
		return ".mp4"
	case strings.Contains(mime, "ogg"):
		return ".ogg"
	case strings.Contains(mime, "mpeg"):
		return ".mp3"
	case strings.Contains(mime, "pdf"):
		return ".pdf"
	default:
		return ".bin"
	}
}

func (srv *webServer) akunStatusSah(w http.ResponseWriter, r *http.Request) (string, bool) {
	akunJID, err := types.ParseJID(r.PathValue("akun"))
	if err != nil || !webAkunDiizinkan(srv.cfg.device, akunJID) {
		tulisJSON(w, http.StatusForbidden, map[string]any{"error": "akun tidak diizinkan"})
		return "", false
	}
	return akunJID.ToNonAD().String(), true
}

type webGrupStatus struct {
	JID          string      `json:"jid"`
	Nama         string      `json:"nama"`
	DariSaya     bool        `json:"dari_saya"`
	Terakhir     int64       `json:"terakhir"`
	BelumDilihat int         `json:"belum_dilihat"`
	Items        []webStatus `json:"items"`
}

func (srv *webServer) tanganiDaftarStatus(w http.ResponseWriter, r *http.Request) {
	akun, sah := srv.akunStatusSah(w, r)
	if !sah {
		return
	}
	srv.bersihkanStatusLama()
	rows, err := srv.db.Query(`
SELECT id, pengirim_jid, nama, dari_saya, waktu, tipe, teks, media_mime, latar, dilihat, proto
FROM status WHERE akun = ? ORDER BY waktu ASC, id ASC`, akun)
	if err != nil {
		tulisJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	defer rows.Close()
	urutan := []string{}
	perPengirim := map[string]*webGrupStatus{}
	for rows.Next() {
		var s webStatus
		var dariSaya, dilihat int
		var latar int64
		var blob []byte
		if err := rows.Scan(&s.ID, &s.Pengirim, &s.Nama, &dariSaya, &s.Waktu, &s.Tipe, &s.Teks, &s.MediaMime, &latar, &dilihat, &blob); err != nil {
			continue
		}
		s.DariSaya = dariSaya == 1
		s.Dilihat = dilihat == 1
		s.Latar = uint32(latar)
		srv.lengkapiMediaStatus(akun, &s, blob)
		grup, ada := perPengirim[s.Pengirim]
		if !ada {
			grup = &webGrupStatus{JID: s.Pengirim, Nama: s.Nama, DariSaya: s.DariSaya, Items: []webStatus{}}
			perPengirim[s.Pengirim] = grup
			urutan = append(urutan, s.Pengirim)
		}
		if grup.Nama == "" {
			grup.Nama = s.Nama
		}
		grup.Items = append(grup.Items, s)
		if s.Waktu > grup.Terakhir {
			grup.Terakhir = s.Waktu
		}
		if !s.Dilihat && !s.DariSaya {
			grup.BelumDilihat++
		}
	}
	rows.Close()
	hasil := []webGrupStatus{}
	for _, jid := range urutan {
		grup := perPengirim[jid]
		if grup.Nama == "" {
			var namaChat string
			srv.db.QueryRow(`SELECT nama FROM chats WHERE akun = ? AND jid = ?`, akun, jid).Scan(&namaChat)
			grup.Nama = namaChat
		}
		hasil = append(hasil, *grup)
	}
	sort.Slice(hasil, func(i, j int) bool {
		if hasil[i].DariSaya != hasil[j].DariSaya {
			return hasil[i].DariSaya
		}
		if (hasil[i].BelumDilihat > 0) != (hasil[j].BelumDilihat > 0) {
			return hasil[i].BelumDilihat > 0
		}
		return hasil[i].Terakhir > hasil[j].Terakhir
	})
	tulisJSON(w, http.StatusOK, map[string]any{"pengirim": hasil})
}

func (srv *webServer) tanganiStatusChat(w http.ResponseWriter, r *http.Request) {
	akun, sah := srv.akunStatusSah(w, r)
	if !sah {
		return
	}
	srv.bersihkanStatusLama()
	rows, err := srv.db.Query(`
SELECT id, pengirim_jid, nama, dari_saya, waktu, tipe, teks, media_mime, proto
FROM status WHERE akun = ? ORDER BY waktu ASC, id ASC`, akun)
	if err != nil {
		tulisJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	pesan := []webPesan{}
	for rows.Next() {
		var p webPesan
		var dariSaya int
		var blob []byte
		if err := rows.Scan(&p.ID, &p.Pengirim, &p.NamaPengirim, &dariSaya, &p.Waktu, &p.Tipe, &p.Teks, &p.MediaMime, &blob); err != nil {
			continue
		}
		p.Akun = akun
		p.Chat = "status@broadcast"
		p.DariSaya = dariSaya == 1
		srv.lengkapiMediaPesan(akun, &p, blob)
		pesan = append(pesan, p)
	}
	rows.Close()
	namaPeta := map[string]string{}
	for i := range pesan {
		if pesan[i].NamaPengirim != "" {
			continue
		}
		nama, ada := namaPeta[pesan[i].Pengirim]
		if !ada {
			nama = srv.namaKontak(akun, pesan[i].Pengirim)
			namaPeta[pesan[i].Pengirim] = nama
		}
		pesan[i].NamaPengirim = nama
	}
	tulisJSON(w, http.StatusOK, map[string]any{"pesan": pesan})
}

func (srv *webServer) kirimTandaStatusAsli(ctx context.Context, akun string, perPengirim map[string][]types.MessageID) (int, int) {
	client := srv.ambilClient(akun)
	if client == nil || !client.IsLoggedIn() {
		gagal := 0
		for _, ids := range perPengirim {
			gagal += len(ids)
		}
		return 0, gagal
	}
	terkirim, gagal := 0, 0
	pertama := true
	for pengirim, ids := range perPengirim {
		pjid, err := types.ParseJID(pengirim)
		if err != nil || len(ids) == 0 {
			gagal += len(ids)
			continue
		}
		if !pertama {
			select {
			case <-ctx.Done():
				gagal += len(ids)
				continue
			case <-time.After(120 * time.Millisecond):
			}
		}
		pertama = false
		for awal := 0; awal < len(ids); awal += 50 {
			akhir := awal + 50
			if akhir > len(ids) {
				akhir = len(ids)
			}
			if err := client.MarkRead(ctx, ids[awal:akhir], time.Now(), types.StatusBroadcastJID, pjid); err != nil {
				gagal += akhir - awal
			} else {
				terkirim += akhir - awal
			}
		}
	}
	return terkirim, gagal
}

func (srv *webServer) tandaiStatusDilihat(ctx context.Context, akun string, pengirim string) (int, int, int) {
	query := `SELECT id, pengirim_jid FROM status WHERE akun = ? AND dari_saya = 0 AND dilihat = 0`
	args := []any{akun}
	if pengirim != "*" {
		query += ` AND pengirim_jid = ?`
		args = append(args, pengirim)
	}
	rows, err := srv.db.Query(query, args...)
	if err != nil {
		return 0, 0, 0
	}
	perPengirim := map[string][]types.MessageID{}
	ditandai := 0
	for rows.Next() {
		var id, dari string
		if rows.Scan(&id, &dari) == nil {
			perPengirim[dari] = append(perPengirim[dari], types.MessageID(id))
			ditandai++
		}
	}
	rows.Close()
	terkirim, gagal := 0, 0
	if ditandai > 0 {
		terkirim, gagal = srv.kirimTandaStatus(ctx, akun, perPengirim)
	}
	if pengirim == "*" {
		srv.db.Exec(`UPDATE status SET dilihat = 1 WHERE akun = ? AND dari_saya = 0`, akun)
	} else {
		srv.db.Exec(`UPDATE status SET dilihat = 1 WHERE akun = ? AND dari_saya = 0 AND pengirim_jid = ?`, akun, pengirim)
	}
	srv.siarkan(map[string]any{"type": "status-dilihat", "akun": akun, "pengirim": pengirim})
	return ditandai, terkirim, gagal
}

func (srv *webServer) tanganiStatusDilihat(w http.ResponseWriter, r *http.Request) {
	akun, sah := srv.akunStatusSah(w, r)
	if !sah {
		return
	}
	var body struct {
		Pengirim string `json:"pengirim"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil || body.Pengirim == "" {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "pengirim wajib diisi"})
		return
	}
	ctx, batal := context.WithTimeout(r.Context(), 60*time.Second)
	defer batal()
	ditandai, terkirim, gagal := srv.tandaiStatusDilihat(ctx, akun, body.Pengirim)
	tulisJSON(w, http.StatusOK, map[string]any{"ok": true, "ditandai": ditandai, "terkirim": terkirim, "gagal": gagal})
}

func (srv *webServer) tanganiStatusTandaiSemua(w http.ResponseWriter, r *http.Request) {
	akun, sah := srv.akunStatusSah(w, r)
	if !sah {
		return
	}
	ctx, batal := context.WithTimeout(r.Context(), 120*time.Second)
	defer batal()
	ditandai, terkirim, gagal := srv.tandaiStatusDilihat(ctx, akun, "*")
	tulisJSON(w, http.StatusOK, map[string]any{"ok": true, "ditandai": ditandai, "terkirim": terkirim, "gagal": gagal})
}

func (srv *webServer) kirimStatusAsli(ctx context.Context, akun string, msg *waE2E.Message, media *webMediaKirim) (types.MessageID, time.Time, *waE2E.Message, error) {
	client := srv.ambilClient(akun)
	if client == nil || !client.IsLoggedIn() {
		return "", time.Time{}, nil, fmt.Errorf("akun belum terhubung")
	}
	if media != nil {
		_, jenisUpload, _, _ := webJenisMedia(media.Mime)
		resp, err := client.Upload(ctx, media.Data, jenisUpload)
		if err != nil {
			return "", time.Time{}, nil, err
		}
		msg = webBangunPesanMedia(*media, resp)
	}
	hasil, err := client.SendMessage(ctx, types.StatusBroadcastJID, msg)
	if err != nil {
		return "", time.Time{}, nil, err
	}
	return hasil.ID, hasil.Timestamp, msg, nil
}

func (srv *webServer) tanganiKirimStatus(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if pulih := recover(); pulih != nil {
			fmt.Println("[mywagua-web] kirim status panic:", pulih)
			tulisJSON(w, http.StatusInternalServerError, map[string]any{"error": "gagal kirim status"})
		}
	}()
	akun, sah := srv.akunStatusSah(w, r)
	if !sah {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, batasVideo+(2<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		tulisJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "berkas terlalu besar, batas video 64 MB"})
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	teks := strings.TrimSpace(r.FormValue("teks"))
	if len([]rune(teks)) > 1024 {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "teks terlalu panjang, maks 1024 karakter"})
		return
	}
	var msg *waE2E.Message
	var media *webMediaKirim
	var dataBerkas []byte
	var mimeBerkas string
	if berkas, kepala, err := r.FormFile("file"); err == nil {
		defer berkas.Close()
		data, err := io.ReadAll(io.LimitReader(berkas, batasVideo+1))
		if err != nil || len(data) == 0 {
			tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "berkas kosong atau gagal dibaca"})
			return
		}
		nama := filepath.Base(strings.TrimSpace(kepala.Filename))
		mimeBerkas = webMimeBerkas(nama, kepala.Header.Get("Content-Type"), data)
		tipe, _, batas, label := webJenisMedia(mimeBerkas)
		if tipe != "image" && tipe != "video" {
			tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "status cuma bisa foto atau video"})
			return
		}
		if int64(len(data)) > batas {
			tulisJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
				"error": fmt.Sprintf("%s terlalu besar, batas %d MB", label, batas>>20),
			})
			return
		}
		media = &webMediaKirim{Nama: nama, Mime: mimeBerkas, Tipe: tipe, Data: data, Caption: teks}
		dataBerkas = data
	} else {
		if teks == "" {
			tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "teks atau berkas wajib diisi"})
			return
		}
		latar := uint32(0xff6366f1)
		if nilai := strings.TrimSpace(r.FormValue("latar")); nilai != "" {
			if parsed, err := strconv.ParseUint(strings.TrimPrefix(nilai, "#"), 16, 32); err == nil {
				latar = uint32(parsed) | 0xff000000
			}
		}
		msg = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text:           proto.String(teks),
			BackgroundArgb: proto.Uint32(latar),
			TextArgb:       proto.Uint32(0xffffffff),
		}}
	}
	ctx, batal := context.WithTimeout(r.Context(), 5*time.Minute)
	defer batal()
	id, waktu, msgKirim, err := srv.kirimStatus(ctx, akun, msg, media)
	if err != nil {
		tulisJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	if waktu.IsZero() {
		waktu = time.Now()
	}
	if media != nil && len(dataBerkas) > 0 {
		berkasCache := filepath.Join(srv.dirCache("media"),
			namaFileAman(akun)+"_"+namaFileAman(types.StatusBroadcastJID.String())+"_"+namaFileAman(string(id))+ekstensiMime(mimeBerkas))
		if err := os.WriteFile(berkasCache, dataBerkas, 0o644); err != nil {
			fmt.Println("[mywagua-web] simpan cache media status gagal:", err)
		}
	}
	pengirim, _ := types.ParseJID(akun)
	srv.simpanStatus(akun, srv.ambilClient(akun), &events.Message{
		Info: types.MessageInfo{
			ID:        id,
			Timestamp: waktu,
			MessageSource: types.MessageSource{
				Chat:     types.StatusBroadcastJID,
				Sender:   pengirim,
				IsFromMe: true,
			},
		},
		Message: msgKirim,
	}, true)
	tulisJSON(w, http.StatusOK, map[string]any{"ok": true, "id": string(id)})
}

func (srv *webServer) tanganiMedia(w http.ResponseWriter, r *http.Request) {
	akun := r.PathValue("akun")
	id := r.PathValue("id")
	chat := r.URL.Query().Get("chat")
	if chat == "" {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "chat wajib diisi"})
		return
	}
	var mime string
	var blob []byte
	var err error
	if chat == types.StatusBroadcastJID.String() {
		err = srv.db.QueryRow(`SELECT media_mime, proto FROM status WHERE akun = ? AND pengirim_jid = ? AND id = ?`,
			akun, r.URL.Query().Get("pengirim"), id).Scan(&mime, &blob)
	} else {
		err = srv.db.QueryRow(`SELECT media_mime, proto FROM messages WHERE akun = ? AND chat_jid = ? AND id = ?`, akun, chat, id).Scan(&mime, &blob)
	}
	if err != nil {
		tulisJSON(w, http.StatusNotFound, map[string]any{"error": "pesan tidak ditemukan"})
		return
	}
	bagianAudio := r.URL.Query().Get("bagian") == "audio"
	if bagianAudio {
		mime = "audio/ogg; codecs=opus"
	}
	berkas := srv.berkasMediaCache(akun, chat, id, mime, bagianAudio)
	if _, err := os.Stat(berkas); err == nil {
		if mime != "" {
			w.Header().Set("Content-Type", mime)
		}
		http.ServeFile(w, r, berkas)
		return
	}
	if len(blob) == 0 {
		tulisJSON(w, http.StatusNotFound, map[string]any{"error": "media tidak tersimpan"})
		return
	}
	if r.URL.Query().Get("thumb") == "1" && !bagianAudio {
		var mentahThumb waE2E.Message
		if proto.Unmarshal(blob, &mentahThumb) == nil {
			if _, thumb := webInfoMedia(&mentahThumb); len(thumb) > 0 {
				w.Header().Set("Content-Type", "image/jpeg")
				w.Header().Set("Cache-Control", "private, max-age=86400")
				w.Write(thumb)
				return
			}
		}
		tulisJSON(w, http.StatusNotFound, map[string]any{"error": "tidak ada thumbnail"})
		return
	}
	if r.URL.Query().Get("unduh") != "1" {
		var mentahUkuran waE2E.Message
		ukuran := int64(0)
		if proto.Unmarshal(blob, &mentahUkuran) == nil {
			ukuran, _ = webInfoMedia(&mentahUkuran)
		}
		tulisJSON(w, http.StatusNotFound, map[string]any{"error": "media belum diunduh", "belum_diunduh": true, "media_ukuran": ukuran})
		return
	}
	var mentah waE2E.Message
	if err := proto.Unmarshal(blob, &mentah); err != nil {
		tulisJSON(w, http.StatusInternalServerError, map[string]any{"error": "proto rusak"})
		return
	}
	m := webBukaBungkus(&mentah)
	if m == nil {
		tulisJSON(w, http.StatusNotFound, map[string]any{"error": "bukan pesan media"})
		return
	}
	var unduhan whatsmeow.DownloadableMessage
	switch {
	case bagianAudio && m.GetStickerMessage() != nil && webAudioStiker(m.GetStickerMessage()) != nil:
		am := webAudioStiker(m.GetStickerMessage())
		if am.GetMimetype() != "" {
			mime = am.GetMimetype()
		}
		unduhan = am
	case bagianAudio:
		tulisJSON(w, http.StatusNotFound, map[string]any{"error": "pesan ini tidak punya suara"})
		return
	case m.GetImageMessage() != nil:
		unduhan = m.GetImageMessage()
	case m.GetVideoMessage() != nil:
		unduhan = m.GetVideoMessage()
	case m.GetAudioMessage() != nil:
		unduhan = m.GetAudioMessage()
	case m.GetDocumentMessage() != nil:
		unduhan = m.GetDocumentMessage()
	case m.GetStickerMessage() != nil:
		unduhan = m.GetStickerMessage()
	default:
		tulisJSON(w, http.StatusNotFound, map[string]any{"error": "bukan pesan media"})
		return
	}
	ctx, batal := context.WithTimeout(r.Context(), 60*time.Second)
	defer batal()
	var data []byte
	if srv.unduhMedia != nil {
		data, err = srv.unduhMedia(ctx, akun, unduhan)
	} else {
		client := srv.ambilClient(akun)
		if client == nil {
			tulisJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "akun belum terhubung"})
			return
		}
		data, err = client.Download(ctx, unduhan)
	}
	if err != nil {
		tulisJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	os.WriteFile(berkas, data, 0o644)
	if mime != "" {
		w.Header().Set("Content-Type", mime)
	}
	w.Write(data)
}

func (srv *webServer) tanganiAvatar(w http.ResponseWriter, r *http.Request) {
	akun := r.PathValue("akun")
	jidStr := r.PathValue("jid")
	jid, err := types.ParseJID(jidStr)
	if err != nil {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "jid tidak valid"})
		return
	}
	berkas := filepath.Join(srv.dirCache("avatar"), namaFileAman(akun)+"_"+namaFileAman(jid.ToNonAD().String())+".jpg")
	if info, err := os.Stat(berkas); err == nil && time.Since(info.ModTime()) < 24*time.Hour {
		w.Header().Set("Content-Type", "image/jpeg")
		http.ServeFile(w, r, berkas)
		return
	}
	client := srv.ambilClient(akun)
	if client == nil || !client.IsLoggedIn() {
		if _, err := os.Stat(berkas); err == nil {
			w.Header().Set("Content-Type", "image/jpeg")
			http.ServeFile(w, r, berkas)
			return
		}
		tulisJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "akun belum terhubung"})
		return
	}
	ctx, batal := context.WithTimeout(r.Context(), 20*time.Second)
	defer batal()
	info, err := client.GetProfilePictureInfo(ctx, webJIDTampil(jid, types.JID{}, client), &whatsmeow.GetProfilePictureParams{Preview: true})
	if err != nil || info == nil || info.URL == "" {
		tulisJSON(w, http.StatusNotFound, map[string]any{"error": "tidak ada foto profil"})
		return
	}
	resp, err := http.Get(info.URL)
	if err != nil {
		tulisJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 5<<20))
	if err != nil || resp.StatusCode != http.StatusOK {
		tulisJSON(w, http.StatusBadGateway, map[string]any{"error": "unduh foto gagal"})
		return
	}
	os.WriteFile(berkas, data, 0o644)
	w.Header().Set("Content-Type", "image/jpeg")
	w.Write(data)
}

func ukuranDirCache(dir string) (int, int64) {
	entri, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0
	}
	jumlah := 0
	var total int64
	for _, e := range entri {
		if e.IsDir() {
			continue
		}
		if info, err := e.Info(); err == nil {
			jumlah++
			total += info.Size()
		}
	}
	return jumlah, total
}

func (srv *webServer) statistikPenyimpanan(akun string) map[string]any {
	var chats, pesan, status int
	srv.db.QueryRow(`SELECT COUNT(*) FROM chats WHERE akun = ?`, akun).Scan(&chats)
	srv.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE akun = ?`, akun).Scan(&pesan)
	srv.db.QueryRow(`SELECT COUNT(*) FROM status WHERE akun = ?`, akun).Scan(&status)
	var dbBytes int64
	for _, akhiran := range []string{"", "-wal", "-shm"} {
		if info, err := os.Stat(srv.cfg.dbPath + akhiran); err == nil {
			dbBytes += info.Size()
		}
	}
	mediaJumlah, mediaBytes := ukuranDirCache(srv.dirCache("media"))
	avatarJumlah, avatarBytes := ukuranDirCache(srv.dirCache("avatar"))
	return map[string]any{
		"db_bytes":      dbBytes,
		"chats":         chats,
		"pesan":         pesan,
		"status":        status,
		"cache_berkas":  mediaJumlah + avatarJumlah,
		"cache_bytes":   mediaBytes + avatarBytes,
		"media_berkas":  mediaJumlah,
		"media_bytes":   mediaBytes,
		"avatar_berkas": avatarJumlah,
		"avatar_bytes":  avatarBytes,
	}
}

func (srv *webServer) tanganiPenyimpanan(w http.ResponseWriter, r *http.Request) {
	akun, sah := srv.akunStatusSah(w, r)
	if !sah {
		return
	}
	tulisJSON(w, http.StatusOK, srv.statistikPenyimpanan(akun))
}

func (srv *webServer) tanganiBersihkanCache(w http.ResponseWriter, r *http.Request) {
	akun, sah := srv.akunStatusSah(w, r)
	if !sah {
		return
	}
	dihapus := 0
	var dibebaskan int64
	for _, nama := range []string{"media", "avatar"} {
		dir := srv.dirCache(nama)
		entri, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entri {
			if e.IsDir() {
				continue
			}
			jalur := filepath.Join(dir, e.Name())
			if info, err := e.Info(); err == nil {
				if os.Remove(jalur) == nil {
					dihapus++
					dibebaskan += info.Size()
				}
			}
		}
	}
	hasil := srv.statistikPenyimpanan(akun)
	hasil["dihapus"] = dihapus
	hasil["dibebaskan_bytes"] = dibebaskan
	tulisJSON(w, http.StatusOK, hasil)
}

func (srv *webServer) ambilProfilSayaAsli(ctx context.Context, akun string) (webProfilSaya, error) {
	profil := webProfilSaya{JID: akun, Nama: srv.namaKontak(akun, akun)}
	client := srv.ambilClient(akun)
	if client == nil {
		return profil, nil
	}
	if client.Store.PushName != "" {
		profil.Nama = client.Store.PushName
	}
	if !client.IsLoggedIn() {
		return profil, nil
	}
	jid, err := types.ParseJID(akun)
	if err != nil {
		return profil, nil
	}
	info, err := client.GetUserInfo(ctx, []types.JID{jid})
	if err == nil {
		if u, ok := info[jid]; ok {
			profil.Tentang = u.Status
			profil.Username = u.Username
		}
	}
	return profil, nil
}

func (srv *webServer) aturFotoProfilAsli(ctx context.Context, akun string, jpegData []byte) error {
	client := srv.ambilClient(akun)
	if client == nil || !client.IsLoggedIn() {
		return fmt.Errorf("akun belum terhubung")
	}
	if _, err := client.SetGroupPhoto(ctx, types.JID{}, jpegData); err != nil {
		return err
	}
	berkas := filepath.Join(srv.dirCache("avatar"), namaFileAman(akun)+"_"+namaFileAman(akun)+".jpg")
	os.Remove(berkas)
	srv.siarkan(map[string]any{"type": "profil", "akun": akun})
	return nil
}

func (srv *webServer) aturNamaProfilAsli(ctx context.Context, akun string, nama string) error {
	client := srv.ambilClient(akun)
	if client == nil || !client.IsLoggedIn() {
		return fmt.Errorf("akun belum terhubung")
	}
	if err := client.SendAppState(ctx, appstate.BuildSettingPushName(nama)); err != nil {
		return err
	}
	client.Store.PushName = nama
	srv.siarkan(map[string]any{"type": "profil", "akun": akun, "nama": nama})
	return nil
}

func (srv *webServer) aturTentangProfilAsli(ctx context.Context, akun string, tentang string) error {
	client := srv.ambilClient(akun)
	if client == nil || !client.IsLoggedIn() {
		return fmt.Errorf("akun belum terhubung")
	}
	if err := client.SetStatusMessage(ctx, types.SetStatusInput{Text: &tentang}); err != nil {
		return err
	}
	srv.siarkan(map[string]any{"type": "profil", "akun": akun, "tentang": tentang})
	return nil
}

func webFotoProfilJPEG(data []byte) []byte {
	gambar, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	batas := gambar.Bounds()
	sisi := batas.Dx()
	if batas.Dy() < sisi {
		sisi = batas.Dy()
	}
	if sisi <= 0 {
		return nil
	}
	xAwal := batas.Min.X + (batas.Dx()-sisi)/2
	yAwal := batas.Min.Y + (batas.Dy()-sisi)/2
	const maks = 640
	sisiBaru := sisi
	if sisiBaru > maks {
		sisiBaru = maks
	}
	kecil := image.NewRGBA(image.Rect(0, 0, sisiBaru, sisiBaru))
	for y := 0; y < sisiBaru; y++ {
		for x := 0; x < sisiBaru; x++ {
			x0 := xAwal + x*sisi/sisiBaru
			x1 := xAwal + (x+1)*sisi/sisiBaru
			y0 := yAwal + y*sisi/sisiBaru
			y1 := yAwal + (y+1)*sisi/sisiBaru
			if x1 <= x0 {
				x1 = x0 + 1
			}
			if y1 <= y0 {
				y1 = y0 + 1
			}
			var r, g, b, n uint64
			for yy := y0; yy < y1; yy++ {
				for xx := x0; xx < x1; xx++ {
					cr, cg, cb, _ := gambar.At(xx, yy).RGBA()
					r += uint64(cr >> 8)
					g += uint64(cg >> 8)
					b += uint64(cb >> 8)
					n++
				}
			}
			kecil.SetRGBA(x, y, color.RGBA{uint8(r / n), uint8(g / n), uint8(b / n), 255})
		}
	}
	var buf bytes.Buffer
	if jpeg.Encode(&buf, kecil, &jpeg.Options{Quality: 88}) != nil {
		return nil
	}
	return buf.Bytes()
}

func (srv *webServer) tanganiProfilSaya(w http.ResponseWriter, r *http.Request) {
	akun, sah := srv.akunStatusSah(w, r)
	if !sah {
		return
	}
	ctx, batal := context.WithTimeout(r.Context(), 15*time.Second)
	defer batal()
	profil, err := srv.ambilProfilSaya(ctx, akun)
	if err != nil {
		tulisJSON(w, http.StatusBadGateway, map[string]any{"error": "gagal ambil profil: " + err.Error()})
		return
	}
	tulisJSON(w, http.StatusOK, profil)
}

func (srv *webServer) tanganiAturFotoProfil(w http.ResponseWriter, r *http.Request) {
	akun, sah := srv.akunStatusSah(w, r)
	if !sah {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 12<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		tulisJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "foto terlalu besar, maks 12 MB"})
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	berkas, _, err := r.FormFile("file")
	if err != nil {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "berkas foto wajib diisi"})
		return
	}
	defer berkas.Close()
	data, err := io.ReadAll(io.LimitReader(berkas, 12<<20))
	if err != nil || len(data) == 0 {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "foto gagal dibaca"})
		return
	}
	jpegData := webFotoProfilJPEG(data)
	if jpegData == nil {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "format foto tidak didukung, pakai JPG atau PNG"})
		return
	}
	ctx, batal := context.WithTimeout(r.Context(), 30*time.Second)
	defer batal()
	if err := srv.aturFotoProfil(ctx, akun, jpegData); err != nil {
		tulisJSON(w, http.StatusBadGateway, map[string]any{"error": "gagal ganti foto profil: " + err.Error()})
		return
	}
	tulisJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (srv *webServer) tanganiAturNamaProfil(w http.ResponseWriter, r *http.Request) {
	akun, sah := srv.akunStatusSah(w, r)
	if !sah {
		return
	}
	var body struct {
		Nama string `json:"nama"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "body tidak valid"})
		return
	}
	nama := strings.TrimSpace(body.Nama)
	if nama == "" {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "nama tidak boleh kosong"})
		return
	}
	if len([]rune(nama)) > 25 {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "nama maks 25 karakter"})
		return
	}
	ctx, batal := context.WithTimeout(r.Context(), 30*time.Second)
	defer batal()
	if err := srv.aturNamaProfil(ctx, akun, nama); err != nil {
		tulisJSON(w, http.StatusBadGateway, map[string]any{"error": "gagal ganti nama: " + err.Error()})
		return
	}
	tulisJSON(w, http.StatusOK, map[string]any{"ok": true, "nama": nama})
}

func (srv *webServer) tanganiAturTentangProfil(w http.ResponseWriter, r *http.Request) {
	akun, sah := srv.akunStatusSah(w, r)
	if !sah {
		return
	}
	var body struct {
		Tentang string `json:"tentang"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "body tidak valid"})
		return
	}
	tentang := strings.TrimSpace(body.Tentang)
	if len([]rune(tentang)) > 139 {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "tentang maks 139 karakter"})
		return
	}
	ctx, batal := context.WithTimeout(r.Context(), 30*time.Second)
	defer batal()
	if err := srv.aturTentangProfil(ctx, akun, tentang); err != nil {
		tulisJSON(w, http.StatusBadGateway, map[string]any{"error": "gagal ganti tentang: " + err.Error()})
		return
	}
	tulisJSON(w, http.StatusOK, map[string]any{"ok": true, "tentang": tentang})
}

func (srv *webServer) tanganiKontak(w http.ResponseWriter, r *http.Request) {
	akun := r.PathValue("akun")
	akunJID, err := types.ParseJID(akun)
	if err != nil || !webAkunDiizinkan(srv.cfg.device, akunJID) {
		tulisJSON(w, http.StatusForbidden, map[string]any{"error": "akun tidak diizinkan"})
		return
	}
	akun = akunJID.ToNonAD().String()
	jid, err := types.ParseJID(r.PathValue("jid"))
	if err != nil || jid.User == "" {
		tulisJSON(w, http.StatusBadRequest, map[string]any{"error": "jid tidak valid"})
		return
	}
	client := srv.ambilClient(akun)
	jid = webJIDTampil(jid, types.JID{}, client)
	hasil := map[string]any{
		"jid":     jid.String(),
		"nama":    srv.namaKontak(akun, jid.String()),
		"tentang": "",
	}
	if client != nil && client.IsLoggedIn() && jid.Server == types.DefaultUserServer {
		ctx, batal := context.WithTimeout(r.Context(), 10*time.Second)
		defer batal()
		if info, err := client.GetUserInfo(ctx, []types.JID{jid}); err == nil {
			if u, ok := info[jid]; ok {
				hasil["tentang"] = u.Status
				if hasil["nama"] == "" && u.VerifiedName != nil && u.VerifiedName.Details != nil {
					hasil["nama"] = u.VerifiedName.Details.GetVerifiedName()
				}
			}
		}
	}
	tulisJSON(w, http.StatusOK, hasil)
}

func (srv *webServer) tanganiWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ch := make(chan []byte, 64)
	srv.subsMu.Lock()
	srv.subs[ch] = struct{}{}
	srv.subsMu.Unlock()
	defer func() {
		srv.subsMu.Lock()
		delete(srv.subs, ch)
		srv.subsMu.Unlock()
	}()
	ctx, batal := context.WithCancel(r.Context())
	defer batal()
	go func() {
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				batal()
				return
			}
		}
	}()
	halo, _ := json.Marshal(map[string]any{"type": "siap"})
	conn.Write(ctx, websocket.MessageText, halo)
	for {
		select {
		case <-ctx.Done():
			return
		case data := <-ch:
			tulisCtx, batalTulis := context.WithTimeout(ctx, 10*time.Second)
			err := conn.Write(tulisCtx, websocket.MessageText, data)
			batalTulis()
			if err != nil {
				return
			}
		}
	}
}
