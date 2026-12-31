package server

import "testing"

// Only a "?" of the configuration, or of a variable that holds an encoded URI, ends
// the path of a replacement.
func TestRewriteDelimiters(t *testing.T) {
	_, dns := startEcho(t)
	inst := buildWithDNS(t, `http { access_log off; error_log stderr crit;
		map $uri $moved {
			/moved https://new.test/page?from=old;
			/moved-drop https://new.test/page?;
			/inner /shop?id=7;
			~^/part/(.*)$ /p/$1?own=1;
		}
		map $moved $chained { ~^(.*)$ $1; }
		map $request_uri $asked { ~^/asked(.*)$ /r$1; }
		server { listen 8080;
			location /path/ { rewrite ^/path/(.*)$ /p/$1 break; proxy_pass http://b.test; }
			location /uri/ { rewrite ^ /p$uri break; proxy_pass http://b.test; }
			location /drop/ { rewrite ^/drop/(.*)$ /p/$1? break; proxy_pass http://b.test; }
			location /query/ { rewrite ^/query/(.*)$ /p?item=$1 break; proxy_pass http://b.test; }
			location /query-only/ { rewrite ^/query-only/(.*)$ /p?item=$1? break; proxy_pass http://b.test; }
			location /bare/ { rewrite ^/bare/(.*)$ /p?$1 break; proxy_pass http://b.test; }
			location /args/ { rewrite ^/args/(.*)$ /p/$1$is_args$args? break; proxy_pass http://b.test; }
			location /inner { rewrite ^ $moved break; proxy_pass http://b.test; }
			location /part/ { rewrite ^ $moved break; proxy_pass http://b.test; }
			location /asked { rewrite ^ $asked? break; proxy_pass http://b.test; }
			location /ext/ { rewrite (?s)^/ext/(.*)$ http://ex.test/$1 redirect; }
			location /ext-query/ { rewrite ^/ext-query/(.*)$ http://ex.test/p?item=$1? permanent; }
			location /local/ { rewrite ^/local/(.*)$ /p/$1 permanent; }
			location /https { rewrite ^ https://$host$request_uri? permanent; }
			location /moved { rewrite ^ $moved permanent; }
			location /host/ { rewrite ^/host/([^/]*)/$ https://$1.ex.test/ redirect; }
		}
	}`, dns)
	for _, c := range []struct {
		target string
		code   int
		want   string // what the backend is sent, or the Location
	}{
		{"/path/a%23b%3Fc=1%20d?x=1", 200, "/p/a%23b%3Fc=1%20d?x=1"},
		{"/path/a%3F?x=1", 200, "/p/a%3F?x=1"}, // no "?" that drops the arguments
		{"/path/a%2Fb?x=1", 200, "/p/a/b?x=1"},
		{"/path/a%253Fb", 200, "/p/a%253Fb"},
		{"/uri/a%3Fb?x=1", 200, "/p/uri/a%3Fb?x=1"},
		{"/drop/a%3Fb?x=1", 200, "/p/a%3Fb"},
		{"/query/a%26b=1%23%20c%3F?x=1", 200, "/p?item=a%26b=1%23%20c?&x=1"},
		{"/query/a?x=1", 200, "/p?item=a&x=1"},
		{"/query-only/a?x=1", 200, "/p?item=a"},
		{"/bare/k=v?x=1", 200, "/p?k=v&x=1"},
		{"/args/a%3Fb?x=1&y=%26", 200, "/p/a%3Fb?x=1&y=%26"},
		{"/args/a", 200, "/p/a"},
		// a map writes "?" itself, but passes on what it has captured
		{"/inner?x=1", 200, "/shop?id=7&x=1"},
		{"/part/a%3Fb?x=1", 200, "/p/a%3Fb?own=1&x=1"},
		{"/asked/a?x=1&y=%26", 200, "/r/a?x=1&y=%26"},
		{"/ext/a%23b%3Fc%20d%0D%0Ae?x=1", 302, "http://ex.test/a%23b%3Fc%20d%0D%0Ae?x=1"},
		{"/ext/a?x=1", 302, "http://ex.test/a?x=1"},
		{"/ext-query/a%26b?x=1", 301, "http://ex.test/p?item=a%26b"},
		{"/local/a%3Fb?x=1", 301, "/p/a%3Fb?x=1"},
		{"/https/a%2Fb?x=%20&y", 301, "https://site.test/https/a%2Fb?x=%20&y"},
		{"/moved?x=1", 301, "https://new.test/page?from=old&x=1"},
		{"/moved-drop?x=1", 301, "https://new.test/page"},
		{"/host/evil.com%23/", 302, "https://evil.com%23.ex.test/"},
	} {
		w := ask(inst, "site.test", c.target)
		got := w.Header().Get("Location")
		if c.code == 200 {
			got, c.want = w.Body.String(), "b.test "+c.want
		}
		if w.Code != c.code || got != c.want {
			t.Errorf("%s:\n got %d %q\nwant %d %q", c.target, w.Code, got, c.code, c.want)
		}
	}
}

// What a map puts into a query string is encoded if the client's URI is the source of
// it, however many maps are in between, and left alone if the configuration is.
func TestMapInQueryString(t *testing.T) {
	_, dns := startEcho(t)
	inst := buildWithDNS(t, `http { access_log off; error_log stderr crit;
		map $uri $item { default none; ~^/m/(?<rest>.*)$ $rest; }
		map $item $again { ~^(.*)$ "x$1"; }
		map $arg_mode $extra { default ""; all "a=1&b=%20&c=$item"; }
		map $args $lang { ~(?:^|&)(lang=[^&]*&?.*)$ $1; }
		map $arg_none $path { default $uri; }
		server { listen 8080; location / {
			proxy_pass http://b.test/p?item=$item&again=$again&path=$path&$extra&$lang;
		} }
	}`, dns)
	for target, want := range map[string]string{
		"/m/a%26b=1%23%20c":       "/p?item=a%26b=1%23%20c&again=xa%26b=1%23%20c&path=/m/a%26b=1%23%20c&&",
		"/m/a%26b?mode=all":       "/p?item=a%26b&again=xa%26b&path=/m/a%26b&a=1&b=%20&c=a%26b&",
		"/x?lang=de%26x&k=1%2B1":  "/p?item=none&again=xnone&path=/x&&lang=de%26x&k=1%2B1",
		"/m/%E4%B8%AD%2B%3B%2525": "/p?item=%E4%B8%AD%2B%3B%2525&again=x%E4%B8%AD%2B%3B%2525&path=/m/%E4%B8%AD%2B%3B%2525&&",
	} {
		if w := ask(inst, "", target); w.Code != 200 || w.Body.String() != "b.test "+want {
			t.Errorf("%s:\n got %d %q\nwant %q", target, w.Code, w.Body, want)
		}
	}
}
