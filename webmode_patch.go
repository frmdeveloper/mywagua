package main

// webmode_patch.go: membuat MYWAGUA_WEB_DEVICE=* (atau all/semua/kosong) berarti
// SEMUA sesi WhatsApp yang hidup ikut masuk panel web, termasuk akun jadibot.
// Tanpa ini, "*" dianggap nomor telepon "*@s.whatsapp.net" sehingga tidak ada
// akun yang cocok dan panel tampil kosong.

import "strings"

func webModeSemua(deviceCfg string) bool {
	v := strings.ToLower(strings.TrimSpace(deviceCfg))
	return v == "" || v == "*" || v == "all" || v == "semua"
}

// webSaringDevice dipanggil web.go di awal webDaftarDevice: kalau mode semua,
// hasilnya cukup penanda "*" (tidak perlu daftar nomor).
func webSaringDevice(deviceCfg string) ([]string, bool) {
	if webModeSemua(deviceCfg) {
		return []string{"*"}, true
	}
	return nil, false
}
