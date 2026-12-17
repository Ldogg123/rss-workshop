package extract

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestDiscoverFeeds(t *testing.T) {
	page := []byte(`<head>
<link rel="ALTERNATE next" type="Application/Rss+XML; charset=utf-8" title=" News &amp;   views " href="updates.xml#one">
<link rel="alternate" type="application/rss+xml" href="updates.xml#two">
<base target="_blank"><base href="../archive/">
<base href="https://ignored.example/">
<link rel="alternate" type="application/atom+xml" href="//feeds.example/atom">
<link rel="alternate stylesheet" type="application/rss+xml" href="/style">
<link rel="alternate" type="text/html" href="/html">
<link rel="alternate" type="application/rss+xml" href="javascript:alert(1)">
<link rel="alternate" type="application/rss+xml" href="https://user:pass@example.org/feed">
<link rel="alternate" type="application/rss+xml" href="#only">
<link rel="notalternate" type="application/rss+xml" href="/other">
<template><link rel="alternate" type="application/rss+xml" href="/template"></template>
</head><body><link rel="alternate" type="application/rss+xml" href="/body"></body>`)
	got, err := DiscoverFeeds(page, "https://site.example/section/news/index.html")
	want := []FeedLink{
		{Title: "News & views", Format: "RSS", URL: "https://site.example/section/archive/updates.xml"},
		{Format: "Atom", URL: "https://feeds.example/atom"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v, want %+v", got, err, want)
	}
}

func TestDiscoverFeedsLimits(t *testing.T) {
	var page strings.Builder
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&page, `<link rel="alternate" type="application/rss+xml" href="feed/%d" title="%s">`, i, strings.Repeat("x", 201))
	}
	got, err := DiscoverFeeds([]byte(page.String()), "https://site.example/news/")
	if err != nil || len(got) != maxFeedLinks || got[0].Title != "" || got[0].URL != "https://site.example/news/feed/0" {
		t.Fatalf("got %d links, %v", len(got), err)
	}
}
