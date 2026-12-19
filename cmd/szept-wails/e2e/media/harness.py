"""Plays one video in a WebKitGTK view and prints the page's report as JSON.

Usage: harness.py <dir> <file>. <dir> holds page.html, frames.js and the
fixture; /blob/<file> is served with the headers szept's writeMedia sets.
"""
import functools, http.server, json, os, sys, threading

import gi
gi.require_version("Gtk", "4.0")
gi.require_version("WebKit", "6.0")
from gi.repository import GLib, Gtk, WebKit

root, name = sys.argv[1], sys.argv[2]
TYPES = {".mp4": "video/mp4", ".webm": "video/webm", ".js": "text/javascript", ".html": "text/html"}


class Handler(http.server.SimpleHTTPRequestHandler):
    def __init__(self, *a, **k):
        super().__init__(*a, directory=root, **k)

    def translate_path(self, path):
        return super().translate_path(path.replace("/blob/", "/", 1))

    def guess_type(self, path):
        return TYPES.get(os.path.splitext(path)[1], "application/octet-stream")

    def end_headers(self):
        self.send_header("X-Content-Type-Options", "nosniff")
        self.send_header("Content-Disposition", "inline")
        super().end_headers()

    def log_message(self, *a):
        pass


srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
threading.Thread(target=srv.serve_forever, daemon=True).start()


def activate(app):
    win = Gtk.ApplicationWindow(application=app)
    view = WebKit.WebView()
    win.set_child(view)
    win.set_default_size(800, 600)
    win.present()

    def title(v, _):
        t = v.get_title() or ""
        if t.startswith("R "):
            print(t[2:], flush=True)
            app.quit()

    view.connect("notify::title", title)
    view.connect("web-process-terminated", lambda *_: (print(json.dumps({"name": name, "crash": True}), flush=True), app.quit()))
    view.load_uri(f"http://127.0.0.1:{srv.server_address[1]}/page.html#{name}")


app = Gtk.Application()
app.connect("activate", activate)
app.run([])
