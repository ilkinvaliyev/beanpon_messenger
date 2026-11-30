package gamealert

import "strings"

// Games — the table games a user can subscribe to (the lobby sources of
// piokio_game). A key outside this list is refused.
var Games = []string{"domino", "pio", "durak", "chess", "nard", "mafia"}

func knownGame(key string) bool {
	for _, g := range Games {
		if g == key {
			return true
		}
	}
	return false
}

// gameNames — the game's name in the push title. A missing language falls
// back to "en".
var gameNames = map[string]map[string]string{
	"domino": {"en": "Domino", "ru": "Домино"},
	"pio":    {"en": "Pio"},
	"durak":  {"en": "Durak", "ru": "Дурак"},
	"chess":  {"az": "Şahmat", "tr": "Satranç", "en": "Chess", "ru": "Шахматы", "uz": "Shaxmat", "es": "Ajedrez", "de": "Schach"},
	"nard":   {"az": "Nərd", "tr": "Tavla", "en": "Backgammon", "ru": "Нарды", "uz": "Nard", "es": "Backgammon", "de": "Backgammon"},
	"mafia":  {"az": "Mafiya", "tr": "Mafya", "en": "Mafia", "ru": "Мафия", "uz": "Mafiya", "es": "Mafia", "de": "Mafia"},
}

// pushTitles / pushBodies — placeholders: {game} {name} {taken} {seats}.
var pushTitles = map[string]string{
	"az": "{game} · oyunçu axtarılır",
	"tr": "{game} · oyuncu aranıyor",
	"en": "{game} · looking for players",
	"ru": "{game} · ищут игроков",
	"uz": "{game} · o‘yinchi qidirilmoqda",
	"es": "{game} · buscan jugadores",
	"de": "{game} · Spieler gesucht",
}

var pushBodies = map[string]string{
	"az": "{name} masa açdı ({taken}/{seats}) — qoşul",
	"tr": "{name} masa açtı ({taken}/{seats}) — katıl",
	"en": "{name} opened a table ({taken}/{seats}) — join in",
	"ru": "{name} открыл(а) стол ({taken}/{seats}) — присоединяйтесь",
	"uz": "{name} stol ochdi ({taken}/{seats}) — qo‘shiling",
	"es": "{name} abrió una mesa ({taken}/{seats}): únete",
	"de": "{name} hat einen Tisch eröffnet ({taken}/{seats}) – mach mit",
}

var supportedLangs = map[string]bool{"az": true, "en": true, "tr": true, "ru": true, "de": true, "es": true, "uz": true}

// normalizeLang — same rule as Laravel NotificationLocale::normalize.
func normalizeLang(raw string) string {
	code := strings.ToLower(strings.TrimSpace(raw))
	if i := strings.IndexAny(code, "-_"); i >= 0 {
		code = code[:i]
	}
	if supportedLangs[code] {
		return code
	}
	return "en"
}

func renderPush(lang, game, name string, taken, seats string) (title, body string) {
	names := gameNames[game]
	gameName := names[lang]
	if gameName == "" {
		gameName = names["en"]
	}
	title, body = pushTitles[lang], pushBodies[lang]
	if title == "" || body == "" {
		title, body = pushTitles["en"], pushBodies["en"]
	}
	r := strings.NewReplacer("{game}", gameName, "{name}", name, "{taken}", taken, "{seats}", seats)
	return r.Replace(title), r.Replace(body)
}
