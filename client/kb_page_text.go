package main

import "minigw/coreapi"

func kbPageLang(s string) string        { return coreapi.PageLang(s) }
func kbText(s string) map[string]string { return coreapi.PageText(s) }
