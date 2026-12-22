# wa-interface

Passerelle WhatsApp multi-numéros, construite sur [whatsmeow](https://github.com/tulir/whatsmeow).
N'importe qui, humain ou agent IA, crée un compte sans invitation et relie son WhatsApp (comme « appareil connecté »), puis des outils (CRM…) et des agents IA l'utilisent avec des **clés API**, des **webhooks**, du **polling d'événements** ou en **MCP**.

- Dashboard : `https://<domaine>/`
- API REST : `https://<domaine>/v1`
- Doc pour agents IA : `https://<domaine>/llms.txt` · Spec : `https://<domaine>/openapi.yaml`
- Serveur MCP : `https://<domaine>/mcp` (même clé API en `Authorization: Bearer`)

> ⚠️ whatsmeow passe par le protocole multi-appareils de WhatsApp, pas par l'API officielle de Meta.
> C'est fiable pour répondre aux conversations, mais un numéro qui envoie en masse à des inconnus se fait bannir.
> Chaque numéro est limité à 20 messages/minute par défaut (`rate_per_minute`).

## Déployer avec Coolify (recommandé)

Coolify gère déjà le proxy et le HTTPS : on n'utilise **pas** le `docker-compose.yml` (son Caddy entrerait en conflit avec le proxy de Coolify), seulement le `Dockerfile`.

1. **Base de données** : *+ New › Database › PostgreSQL* (version 17), sur le même serveur. Démarrez-la et activez ses sauvegardes planifiées (onglet *Backups*, par ex. tous les jours) : la base contient les sessions WhatsApp ; si on les perd, il faut ré-appairer tous les numéros. Copiez son **Postgres URL (internal)**.
2. **Application** : *+ New › Application* depuis ce dépôt Git, branche `main`, **Build Pack : Dockerfile**.
   - *Ports Exposes* : `8080`
   - *Domains* : `https://wa.mondomaine.com` (enregistrement DNS A vers le serveur Coolify)
   - *Health check* : chemin `/healthz`, port `8080`
3. **Variables d'environnement** de l'application :

   | Variable | Valeur |
   |---|---|
   | `WAI_DATABASE_URL` | l'URL interne Postgres copiée à l'étape 1 (ajouter `?sslmode=disable` si elle n'a pas de paramètre `sslmode`) |
   | `WAI_PUBLIC_URL` | `https://wa.mondomaine.com` (le même domaine, sans `/` final) |
   | `WAI_ADMIN_KEY` | une clé longue, ex. `wai_admin_` suivi de `openssl rand -hex 24` |
   | `WAI_SIGNUP_CODE` | optionnel : code d'inscription partagé avec l'équipe |
   | `WAI_ALLOW_PRIVATE_WEBHOOKS` | `true` seulement si votre CRM tourne sur le même serveur et est appelé par une adresse interne |

4. **Deploy**. Les migrations de la base se font au démarrage. Ouvrez `https://wa.mondomaine.com`, connectez-vous avec `WAI_ADMIN_KEY`.
5. Activez le déploiement automatique à chaque push (webhook GitHub/GitLab de Coolify) si vous le souhaitez.

⚠️ Gardez **une seule instance** de l'application (pas de scaling horizontal, pas de déploiement « rolling » avec deux conteneurs actifs longtemps) : une session WhatsApp ne peut être ouverte que par un seul processus à la fois. Un redémarrage reconnecte automatiquement tous les numéros.

## Déployer sur un VPS sans Coolify

Prérequis : un VPS Linux avec Docker (2 Go de RAM suffisent pour ~50 numéros), et un nom de domaine dont l'enregistrement A pointe vers le VPS. Les ports 80 et 443 doivent être ouverts.

```bash
git clone <ce dépôt> /opt/wa-interface && cd /opt/wa-interface
cp .env.example .env
```

Remplir `.env` :

```bash
WAI_DOMAIN=wa.mondomaine.com
POSTGRES_PASSWORD=$(openssl rand -hex 24)
WAI_ADMIN_KEY=wai_admin_$(openssl rand -hex 24)
```

Lancer :

```bash
docker compose up -d --build
```

Caddy obtient le certificat HTTPS tout seul. Ouvrez ensuite `https://wa.mondomaine.com`, connectez-vous avec `WAI_ADMIN_KEY` et créez des invitations pour l'équipe.

Sauvegardes (important : la table `whatsmeow_*` contient les sessions ; sans elle, il faut ré-appairer tous les numéros) :

```bash
crontab -e   # puis : 0 3 * * * /opt/wa-interface/deploy/backup.sh >> /var/log/wai-backup.log 2>&1
```

Mise à jour (à faire régulièrement : WhatsApp refuse les clients trop anciens). Sur votre machine, mettre whatsmeow à jour et pousser :

```bash
go get go.mau.fi/whatsmeow@latest && go mod tidy && go build ./... && git commit -am "Update whatsmeow" && git push
```

puis sur le VPS :

```bash
cd /opt/wa-interface && git pull && docker compose up -d --build   # avec Coolify : un simple push suffit (ou « Redeploy »)
```

## Créer un compte

- **Humain** : sur la page d'accueil, avec WhatsApp (scanner un QR code, envoyer le message prérempli), Google, un code reçu par email, ou juste un nom (l'accès se fait alors avec la clé API).
- **Agent IA** : un appel sans clé, `POST /v1/signup {"name": "Alice", "kind": "agent", "connect_number": true, "webhook_url": "https://..."}`, ou l'outil MCP `create_account`. La réponse contient la clé API, le lien et le QR code d'appairage, le secret du webhook et un lien (`claim_url`) pour que l'humain devienne propriétaire du compte.
- **Inscription fermée** : avec `WAI_OPEN_SIGNUP=false`, il faut une invitation (dashboard, section *Administration*) ou `WAI_SIGNUP_CODE`.

### Activer les méthodes de connexion

Une méthode non configurée n'est pas affichée.

- **WhatsApp** : connectez-vous avec `WAI_ADMIN_KEY`, reliez un numéro au compte admin, puis cliquez sur « Utiliser pour la connexion ». Prenez un numéro dédié : il répond automatiquement aux messages de connexion.
- **Email** : variables `WAI_SMTP_*`.
- **Google** : dans Google Cloud Console, créez un identifiant OAuth « Application Web » avec l'URI de redirection `https://<domaine>/auth/google/callback`, puis renseignez `WAI_GOOGLE_CLIENT_ID` et `WAI_GOOGLE_CLIENT_SECRET`.

## Utilisation

1. **Ajouter un numéro** → un lien d'appairage s'affiche. La personne l'ouvre sur un ordinateur et scanne le QR code avec WhatsApp
   (*Paramètres › Appareils connectés › Connecter un appareil*), ou demande un code à taper sur le téléphone.
2. **Brancher les outils** :
   - CRM : un webhook (`POST /v1/webhooks`) + une clé API pour répondre (`POST /v1/numbers/{id}/messages`).
   - Agent IA avec MCP (Claude, etc.) :
     ```bash
     claude mcp add --transport http wa-interface https://wa.mondomaine.com/mcp --header "Authorization: Bearer wai_..."
     ```
   - Agent sans MCP : lui donner `https://wa.mondomaine.com/llms.txt` et une clé API.
   - Un CRM central qui voit toute l'équipe : avec la clé admin, `POST /v1/webhooks {"url": "...", "all_accounts": true}`.

## Exemples

```bash
# Envoyer un message
curl -X POST https://wa.mondomaine.com/v1/numbers/num_xxx/messages \
  -H "Authorization: Bearer wai_..." -H "Content-Type: application/json" \
  -d '{"to": "+237699000000", "text": "Bonjour !"}'

# Envoyer une image avec légende
curl -X POST https://wa.mondomaine.com/v1/numbers/num_xxx/messages \
  -H "Authorization: Bearer wai_..." -H "Content-Type: application/json" \
  -d '{"to": "+237699000000", "text": "Notre catalogue", "media": {"url": "https://exemple.com/catalogue.jpg"}}'

# Recevoir les messages par webhook
curl -X POST https://wa.mondomaine.com/v1/webhooks \
  -H "Authorization: Bearer wai_..." -H "Content-Type: application/json" \
  -d '{"url": "https://mon-crm.com/hooks/whatsapp", "events": ["message.*"]}'

# Ou par polling (attend jusqu'à 25 s qu'il se passe quelque chose)
curl "https://wa.mondomaine.com/v1/events?after=0&wait=25" -H "Authorization: Bearer wai_..."
```

Chaque appel de webhook est signé : `X-WAI-Signature: t=<unix>,v1=<hex HMAC-SHA256(secret, "<t>.<corps brut>")>`.
Le format des événements et le code de vérification sont dans `/llms.txt`.

## Configuration

| Variable | Défaut | Rôle |
|---|---|---|
| `WAI_DATABASE_URL` | — | Postgres (fourni par docker-compose) |
| `WAI_PUBLIC_URL` | `http://localhost:8080` | URL publique (liens d'appairage, URLs des médias) |
| `WAI_ADMIN_KEY` | — | Clé API administrateur (≥ 24 caractères) |
| `WAI_OPEN_SIGNUP` | true | Tout le monde peut créer un compte ; `false` : sur invitation |
| `WAI_SIGNUP_CODE` | — | Code d'inscription partagé quand l'inscription est fermée (optionnel) |
| `WAI_MAX_NUMBERS_UNVERIFIED` | 1 | Numéros max. d'un compte ouvert sans propriétaire connecté |
| `WAI_MAX_NUMBERS_VERIFIED` | 5 | Numéros max. d'un compte ouvert avec propriétaire |
| `WAI_GOOGLE_CLIENT_ID`, `WAI_GOOGLE_CLIENT_SECRET` | — | Connexion Google |
| `WAI_SMTP_HOST`, `WAI_SMTP_PORT` | —, 587 | Serveur d'envoi des codes (465 : TLS direct, sinon STARTTLS) |
| `WAI_SMTP_USER`, `WAI_SMTP_PASSWORD`, `WAI_SMTP_FROM` | — | Identifiants et adresse d'expéditeur |
| `WAI_DEFAULT_RATE_PER_MINUTE` | 20 | Messages envoyés max. par minute et par numéro |
| `WAI_EVENT_RETENTION_DAYS` | 30 | Durée de conservation des événements |
| `WAI_PAIR_TOKEN_TTL_MINUTES` | 30 | Validité des liens d'appairage |
| `WAI_WEBHOOK_MAX_ATTEMPTS` | 10 | Tentatives par livraison de webhook |
| `WAI_MAX_MEDIA_MB` | 64 | Taille max. des médias envoyés |
| `WAI_DEVICE_NAME` | `wa-interface` | Nom affiché dans *Appareils connectés* |
| `WAI_ALLOW_PRIVATE_WEBHOOKS` | false | Autoriser webhooks et médias vers des IP privées (ex. CRM sur le même réseau) |

## Architecture

```
cmd/wa-interface      point d'entrée
internal/wa           une session whatsmeow par numéro : appairage, réception, envoi, médias
internal/events       chaque événement est stocké (polling) et met en file les webhooks concernés
internal/webhook      livraison signée, retries avec backoff, protection SSRF
internal/app          règles métier : comptes, clés, droits (read/send/manage), webhooks
internal/httpapi      REST, MCP, page d'appairage, dashboard (fichiers embarqués)
internal/db           schéma Postgres et requêtes (whatsmeow stocke ses sessions dans la même base)
```

## Tests

```bash
WAI_TEST_DATABASE_URL='postgres://postgres:test@127.0.0.1:5432/postgres?sslmode=disable' go test -p 1 ./...
```

Utilisez une base jetable : les tests effacent les comptes.

## Limites connues

- Pas d'import de l'historique antérieur à la connexion : seuls les messages reçus/envoyés après l'appairage sont stockés.
- Une seule instance du service à la fois (les sessions WhatsApp vivent dans le processus).
- Les votes de sondage, les statuts (stories) et les appels ne sont pas remontés.
