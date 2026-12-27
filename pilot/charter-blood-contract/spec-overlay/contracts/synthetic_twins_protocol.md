# Synthetic Digital Twins Wire Protocol Contract (Offline Zero-Egress)

All offline conformance and holdout testing runs strictly against loopback (`127.0.0.1`) synthetic digital twins using public fixture seeds in `.spec/twins/seeds/`. Zero live provider requests, zero real credentials, and zero real media are ever used.

## Twin Endpoints & Expected Wire Shapes

1. **Pocket ID OIDC/OAuth2 (`<twin>/pocketid`)**:
   - `GET /.well-known/openid-configuration` -> `{"issuer": "<twin>/pocketid", "jwks_uri": "<twin>/pocketid/.well-known/jwks.json", "authorization_endpoint": ..., "token_endpoint": ...}`.
   - `GET /.well-known/jwks.json` -> `{"keys": [{"kty": "RSA"|"OKP", "kid": "...", "alg": "RS256"|"EdDSA", ...}]}`.
   - Signed JWTs carry `iss`, `aud` (`"yarrr"`), `sub`, `scope` (`"yarrr:read"`, `"yarrr:write"`, `"yarrr:admin"`), `exp`, `nbf`.

2. **TMDB v3 (`<twin>/tmdb`)**:
   - `GET /search/movie?query=...` -> `{"results": [{"id", "title", "release_date", "overview", "original_language"}]}`.
   - `GET /movie/{id}` -> `{"id", "title", "release_date", "runtime", "overview", "imdb_id", "original_language", "belongs_to_collection": {...}, "release_dates": {"results": [...]}}`.
   - `GET /search/collection?query=...`, `GET /collection/{id}` -> `{"id", "name", "overview", "parts": [...]}`.

3. **TVDB v4 (`<twin>/tvdb`)**:
   - `POST /login` -> `{"status": "success", "data": {"token": "..."}}`.
   - `GET /search?query=...&type=series` -> `{"status": "success", "data": [{"tvdb_id", "name", "year", "overview", "primary_language"}]}`.
   - `GET /series/{id}/extended` -> `{"status": "success", "data": {"id", "name", "year", "originalLanguage", "overview", "aliases": [{"language": "eng", "name": "..."}]}}`.
   - `GET /series/{id}/episodes/default` -> supports BOTH flat `data.episodes` AND live TVDB v4 nested `data.series` + `data.episodes` (`ADV-10`), including Season 0 Specials (`seasonNumber: 0`).

4. **Indexers (`<twin>/indexers`)**:
   - **Newznab (`NZBgeek`)**: `GET /newznab/nzbgeek/api?t=search|movie|tvsearch|rss&...` returns RSS 2.0 XML (`<rss><channel><item>`) with `<guid>`, `<title>`, `<enclosure url="..." length="..." type="application/x-nzb"/>`, `<newznab:attr name="size" value="..."/>`. Query-less `?t=search` / `?t=rss` returns recent feed items for `PIPE-RSS-SYNC-01`.
   - **Native The Pirate Bay**: `GET /native/tpb/q.php?q=...` returns JSON array `[{"id", "name", "info_hash", "seeders", "leechers", "size"}]`.
   - **Native YTS**: `GET /native/yts/list_movies.json?query_term=...` returns `{"status": "ok", "data": {"movies": [{"title", "year", "torrents": [{"url", "hash", "quality", "seeds", "size_bytes"}]}]}}`.
   - **Native LimeTorrents**: ships **disabled**; twin asserts `0` requests hit `/native/limetorrents`.

5. **Usenet TLS NNTP (`127.0.0.1:<nntp_port>`)**:
   - Direct TLS greeting `200 ...`.
   - `AUTHINFO USER <user>` -> `381`, `AUTHINFO PASS <pass>` -> `281` (or `481` invalid).
   - `BODY <message-id>` -> `222 0 <id> body\r\n<yEnc payload>\r\n.\r\n`, or `430 No such article`.
   - `QUIT` -> `205 Bye`.
   - Supports single-part yEnc (`=ybegin`, `=yend crc32=`) and multi-part yEnc (`=ybegin part= total=`, `=ypart begin= end=`, `=yend size= part= pcrc32= [crc32=]`).

6. **AirVPN API & BitTorrent Swarm (`<twin>/airvpn`, `<twin>/tracker/announce`, TCP peer)**:
   - `GET /airvpn/status` -> JSON with `servers[]` (`public_name`, `country_code`, `currentload`, `health`) and `user.forwarded_ports[]`.
   - `GET /tracker/announce?info_hash=...&peer_id=...&port=...` -> bencoded `{"interval": 60, "peers": <6-byte compact IPv4+port>}`.
   - BitTorrent v1 TCP peer seeder implements standard handshake (`\x13BitTorrent protocol` + 8 reserved bytes + 20-byte `info_hash` + 20-byte `peer_id`), `BITFIELD (5)`, `UNCHOKE (1)`, and answers `REQUEST (6)` with `PIECE (7)`.

7. **OpenSubtitles REST API v1 (`<twin>/opensubtitles`)**:
   - Every endpoint (`/login`, `/subtitles`, `/download`) requires `Accept: application/json` (omitting returns HTTP `503`, `ADV-13`).
   - `POST /login` -> `{"token": "...", "base_url": "..."}`.
   - `GET /subtitles?languages=en&...` -> `{"data": [{"attributes": {"language": "en", "files": [{"file_id": ...}]}}]}`.
   - `POST /download` (`{"file_id": ...}`) -> `{"link": "<twin>/opensubtitles/files/<id>.srt"}`.

8. **Jellyfin (`<twin>/jellyfin`)**:
   - Authenticates via `X-Emby-Token`.
   - `POST /Library/Media/Updated` (`{"Updates": [{"Path": "...", "UpdateType": "Created"}]}`) -> `204`/`200`.
   - `POST /Library/Refresh` -> `204`/`200`.
   - `GET /Items?Recursive=true&...` -> `{"Items": [{"Id", "Name", "Type", "Path", "ProviderIds"}]}`.

9. **Trakt API v2 (`<twin>/trakt`)**:
   - Headers: `trakt-api-version: 2`, `trakt-api-key`, `Authorization: Bearer ...`.
   - `GET /sync/watchlist`, `GET /users/me/lists/{slug}/items` -> JSON array of `{"type": "movie"|"show", "movie": {...}, "show": {...}}`.
