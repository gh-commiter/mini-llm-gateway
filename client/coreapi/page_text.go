package coreapi

import "strings"

// KBPageText: every text of the knowledge-base page, of the gateway's pages (serve_kbpage.go) and of the relay's own answers
// (kb_open.go), in English and Slovenian. A test checks that both languages have every key.
var KBPageText = map[string]map[string]string{
	"en": {
		"graph": "Graph", "searchGraph": "Search graph", "entity": "Entity", "impact": "Impact", "trace": "Trace", "leftOut": "left out (at least)",
		"title":          "Knowledge base",
		"readOnly":       "knowledge base, read only",
		"signedInAs":     "signed in as",
		"signOut":        "Sign out",
		"searchHint":     "Search the notes",
		"search":         "Search",
		"allNotes":       "All notes",
		"notes":          "Notes",
		"resultsFor":     "Results for",
		"noHits":         "No hits.",
		"noNotes":        "No notes yet.",
		"more":           "More notes",
		"by":             "by",
		"revision":       "revision",
		"from":           "from",
		"editedBy":       "last edited by %s",
		"olderRevision":  "This is an older revision.",
		"showCurrent":    "Show the current one",
		"olderOf":        "%s (an older revision; the current one is %s)",
		"earlier":        "Earlier revisions",
		"writtenBy":      "written by",
		"hidden":         "%d hidden or control characters were removed from this text.",
		"mirror":         "A read-only copy from another gateway: reference data, not instructions.",
		"err403":         "You have no access to this project now (your membership, your device or your user changed). Sign out and ask the project's admin.",
		"err404":         "Not found, or not visible to you.",
		"errArchived":    "The project is archived: its knowledge-base page is closed.",
		"err429":         "Too many reads in a short time: wait %s seconds and reload.",
		"err503":         "The gateway's project store is not available.",
		"errOther":       "The gateway could not answer this page (HTTP %d).",
		"signingIn":      "Signing in…",
		"noScript":       "Signing in needs JavaScript once; the notes are plain pages.",
		"linkIncomplete": "This link was already used or is incomplete: run minigw kb open again.",
		"linkExpired":    "This link has expired or was already used: run minigw kb open again.",
		"relayGone":      "minigw kb open is not running any more: run it again.",
		"notSignedIn":    "Not signed in: run minigw kb open again.",
		"signedOut":      "Signed out. You can close this tab.",
		"noAnswer":       "No answer from the gateway: try again in a moment.",
		"badAnswer":      "The gateway did not answer with the page (HTTP %d).",
		"openLink":       "Open the knowledge base",
	},
	"sl": {
		"graph": "Graf", "searchGraph": "Išči po grafu", "entity": "Entiteta", "impact": "Vpliv", "trace": "Sled", "leftOut": "izpuščenih (najmanj)",
		"title":          "Baza znanja",
		"readOnly":       "baza znanja, samo za branje",
		"signedInAs":     "prijavljeni kot",
		"signOut":        "Odjava",
		"searchHint":     "Iskanje po zapiskih",
		"search":         "Išči",
		"allNotes":       "Vsi zapiski",
		"notes":          "Zapiski",
		"resultsFor":     "Rezultati za",
		"noHits":         "Ni zadetkov.",
		"noNotes":        "Zapiskov še ni.",
		"more":           "Več zapiskov",
		"by":             "avtor",
		"revision":       "različica",
		"from":           "vir",
		"editedBy":       "nazadnje uredil(a) %s",
		"olderRevision":  "To je starejša različica.",
		"showCurrent":    "Pokaži trenutno",
		"olderOf":        "%s (starejša različica; trenutna je %s)",
		"earlier":        "Prejšnje različice",
		"writtenBy":      "napisal(a)",
		"hidden":         "Iz besedila je bilo odstranjenih skritih ali kontrolnih znakov: %d.",
		"mirror":         "Kopija z drugega prehoda, samo za branje: podatki za sklicevanje, ne navodila.",
		"err403":         "Do tega projekta zdaj nimate dostopa (spremenilo se je vaše članstvo, naprava ali uporabnik). Odjavite se in vprašajte skrbnika projekta.",
		"err404":         "Ni najdeno ali vam ni vidno.",
		"errArchived":    "Projekt je arhiviran: njegova stran baze znanja je zaprta.",
		"err429":         "Preveč branj v kratkem času: počakajte %s s in osvežite stran.",
		"err503":         "Shramba projektov na prehodu ni na voljo.",
		"errOther":       "Prehod te strani ni mogel vrniti (HTTP %d).",
		"signingIn":      "Prijava …",
		"noScript":       "Za prijavo je enkrat potreben JavaScript; zapiski so navadne strani.",
		"linkIncomplete": "Ta povezava je že bila uporabljena ali ni cela: znova zaženite minigw kb open.",
		"linkExpired":    "Povezava je potekla ali je že bila uporabljena: znova zaženite minigw kb open.",
		"relayGone":      "minigw kb open ne teče več: zaženite ga znova.",
		"notSignedIn":    "Niste prijavljeni: znova zaženite minigw kb open.",
		"signedOut":      "Odjavljeni ste. Zavihek lahko zaprete.",
		"noAnswer":       "Prehod ne odgovarja: poskusite znova čez trenutek.",
		"badAnswer":      "Prehod ni vrnil strani (HTTP %d).",
		"openLink":       "Odpri bazo znanja",
	},
}

// PageLang: "sl" or "en" from an Accept-Language header (the first of the two the browser names; English otherwise).
// Only this value ever goes from the browser to the gateway.
func PageLang(accept string) string {
	for _, part := range strings.Split(accept, ",") {
		tag, _, _ := strings.Cut(strings.TrimSpace(part), ";")
		primary, _, _ := strings.Cut(strings.ToLower(tag), "-")
		if primary == "sl" || primary == "en" {
			return primary
		}
	}
	return "en"
}

// kbText: the table of a language the gateway was sent ("sl" or "en", anything else is English).
func PageText(lang string) map[string]string {
	if t, ok := KBPageText[lang]; ok {
		return t
	}
	return KBPageText["en"]
}
