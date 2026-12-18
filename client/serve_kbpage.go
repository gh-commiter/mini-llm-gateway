package main

import "minigw/coreapi"

var kbPagePath = coreapi.KBPagePath
var kbPageText = coreapi.KBPageText

const (
	kbPageNonceHeader = "X-Minigw-Page-Nonce"
	kbPageTokenHeader = "X-Minigw-Page-Token"
	kbPageGraphHeader = "X-Minigw-Page-Graph"
	kbPageLangHeader  = "X-Minigw-Page-Lang"
	kbPageEventHeader = "X-Minigw-Page-Event"
)

func kbPageCSP(n string) string { return coreapi.PageCSP(n) }
