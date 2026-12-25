# TikTok Extractor

A small local app for saving ideas from TikTok videos and photo posts. You paste a link, a model reads the speech and the on-screen text, and the app files the result in your collections.

- Go backend using the standard library, with a single-page web UI embedded in the binary
- Uses the Google Gemini API with your own free key
- Downloads media with tikwm.com or yt-dlp

## Build

```
go build -o TikTok-Extractor.exe
```

Run the binary and it opens the UI in your browser. The interface is in Romanian.
