# ArchiLAN Orchestrateur

[![CI](https://github.com/ArchiLAN-dev/archilan-orchestrateur/actions/workflows/ci.yml/badge.svg?branch=master)](https://github.com/ArchiLAN-dev/archilan-orchestrateur/actions/workflows/ci.yml)

Service Go qui génère les parties [Archipelago](https://archipelago.gg) et pilote leurs conteneurs Docker pour [archilan.fr](https://archilan.fr).

## Place dans le système ArchiLAN

- L'API Symfony d'[archilan.fr](https://github.com/ArchiLAN-dev/archilan.fr) l'appelle en REST (`Authorization: Bearer <API_KEY>`) : dépôt et introspection des apworlds, générations de test, génération puis lancement, arrêt et relance des sessions.
- Il lance les conteneurs à partir de l'image [`archilan-archipelago`](https://github.com/ArchiLAN-dev/archilan-archipelago) (`AP_IMAGE`) : générations ponctuelles, puis un serveur `ap-server-{sessionId}` par session, avec un volume pour ses fichiers.
- Pour chaque session, il démarre aussi un conteneur [`Archipelago-Bridge`](https://github.com/ArchiLAN-dev/Archipelago-Bridge) (`BRIDGE_IMAGE`), `archilan-bridge-{sessionId}`, qui se connecte au serveur de la session en WebSocket et l'expose en REST.
- Il signale les changements d'état des sessions à l'API par un webhook signé en HMAC-SHA256 (en-tête `X-Signature-256`).
- Son état tient dans une base SQLite (`DB_PATH`) ; apworlds, YAML et sauvegardes sont stockés dans MinIO (S3).

## Lancement local

Prérequis : Go (version de `go.mod`) et un démon Docker joignable. Le service lit sa configuration dans l'environnement uniquement (pas de chargement de `.env`) :

```sh
export API_KEY=change_me BRIDGE_TOKEN=change_me DB_PATH=./orchestrateur.db
go run ./cmd/orchestrateur        # écoute sur :8000 (PORT)
```

`GET /health` répond sans authentification. La documentation OpenAPI est dans [`docs/swagger.yaml`](docs/swagger.yaml), servie aussi sur `/docs/index.html` (authentifié). L'image de production se construit avec le [`Dockerfile`](Dockerfile).

## Tests

```sh
go vet ./...
go run honnef.co/go/tools/cmd/staticcheck@2026.2.2 ./...
go test -race ./...               # -race nécessite cgo (gcc)
```

La CI ([`ci.yml`](.github/workflows/ci.yml)) rejoue ces trois étapes sur chaque PR, et l'image n'est publiée sur GHCR qu'après leur succès.

## Variables d'environnement principales

[`.env.example`](.env.example) les documente ; la liste complète et les valeurs par défaut sont dans [`internal/config/config.go`](internal/config/config.go).

| Variable | Rôle |
|---|---|
| `API_KEY`, `BRIDGE_TOKEN` | Obligatoires : jeton attendu de l'API, jeton partagé avec les bridges |
| `PORT`, `DB_PATH`, `DOCKER_HOST` | Port HTTP (8000), base SQLite, socket Docker |
| `AP_IMAGE`, `BRIDGE_IMAGE` | Images du serveur Archipelago et du bridge |
| `PORT_RANGE_START`, `PORT_RANGE_END` | Plage de ports des bridges (le port Archipelago est décalé de `AP_SERVER_PORT_OFFSET`) |
| `AP_PUBLISH_HOST_PORT`, `PROXY_NETWORK` | Publication des ports sur l'hôte (local) ou passage par le reverse proxy (production) |
| `WEBHOOK_URL`, `WEBHOOK_SECRET` | Webhook vers l'API et son secret de signature |
| `MINIO_*` | Stockage S3 ; `MINIO_ENDPOINT` vide le désactive |

## Licence

Distribué sous la Licence publique de l'Union européenne (EUPL) v1.2, voir [`LICENSE`](LICENSE). © 2026 Jean Marius.

Le nom et le logo ArchiLAN ne sont pas couverts par cette licence.
