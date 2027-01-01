# davcloud

[![ci](https://github.com/gnacho/davcloud/actions/workflows/ci.yml/badge.svg)](https://github.com/gnacho/davcloud/actions/workflows/ci.yml)

[English](README.md) | [Español](README.es.md)

Un **servidor CalDAV + CardDAV en Go**, de binario único, construido como
reemplazo drop-in de [Radicale](https://radicale.org/): habla las mismas
URLs, lee y escribe el mismo layout de datos en disco y obtiene los usuarios
de la misma cabecera que inyecta un proxy inverso. Pensado para colocarse
detrás de un despliegue de
[OpenCloud](https://github.com/opencloud-eu/opencloud) (su despliegue de
referencia trae Radicale exactamente así), pero funciona detrás de cualquier
proxy que autentique e inyecte la identidad.

Un binario estático (~7 MB), sin dependencias de runtime, sin base de datos:
el binario y el volumen de datos son todo el despliegue (también publicamos
una imagen de contenedor, para quien la prefiera).

## Qué hace

- **CalDAV**: descubrimiento de calendarios, REPORTs `calendar-query` y
  `calendar-multiget` (con expansión server-side de RRULE/RDATE/EXDATE en
  las queries de rango), `sync-collection` (RFC 6578) para sincronización
  incremental, MKCALENDAR, free-busy.
- **CardDAV**: descubrimiento de libretas, REPORTs `addressbook-query` y
  `addressbook-multiget`, MKCOL, el mismo endpoint de sync.
- **Plomería DAV común**: PROPFIND (Depth 0/1/infinity, `prop`/`allprop`/
  `propname`, propstat 404 para propiedades desconocidas), PROPPATCH con
  atomicidad RFC 4918 (renombrar, `calendar-color`, descripciones), PUT/GET
  condicionales (`If-Match`, `If-None-Match`, 304), DELETE, MKCOL/MKCALENDAR,
  OPTIONS y descubrimiento `/.well-known/caldav|carddav`.
- **Multiusuario, auth agnóstica del proxy**: cada petición lleva la identidad
  en una cabecera que inyecta el proxy (`X-Remote-User` por defecto,
  configurable); el servidor nunca pide contraseñas. Emparejalo con
  cualquier proxy inverso que autentique (el proxy de OpenCloud, Authelia,
  tinyauth, oauth2-proxy, Caddy...).
- **Bootstrap automático por usuario**: el primer acceso crea "Personal
  Calendar" y "Personal Address Book" del usuario, como las colecciones
  predefinidas de Radicale.
- **Avisos push** (opcional): con [WebDAV-Push](https://github.com/bitfireAT/webdav-push),
  DAVx5 se entera de un cambio en segundos sin esperar a su próxima
  sincronización.
- Además, una web UI opcional integrada (React + FullCalendar) para uso
  standalone, servida por el mismo binario.

Lo que deliberadamente **no** hace (todavía): invitaciones (iMIP),
compartición de calendarios entre usuarios y edición de recurrencias en la
web UI.

## Cómo lo hace

```
clientes (DAVx5, Thunderbird, iOS, apps web)
      |  /caldav/*  /carddav/*
      v
proxy inverso con auth  (autentica -> X-Remote-User: <id usuario>)
      |  quita el prefijo, pone X-Script-Name
      v
davcloud  127.0.0.1:5232  (un binario estático)
      |
      v
volumen de datos, layout "multifilesystem" de Radicale

<volumen>/collection-root/<usuario>/<coleccion>/.Radicale.props
<volumen>/collection-root/<usuario>/<coleccion>/<item>.ics|.vcf
```

- **URLs planas, compatibles con Radicale**:
  `/caldav/<usuario>/<coleccion>/<item>`. La mayor parte de la plomería DAV
  vive en `internal/dav`, escrita para exactamente ese layout. `go-webdav`
  (la librería) se sigue usando donde brilla: el motor de filtros de
  `calendar-query`/`multiget`, que incluso expande recurrencias.
- **Almacenamiento byte a byte**: los items se guardan exactamente como los
  envió el cliente y se sirven sin cambios, así que un volumen escrito por
  davcloud es indistinguible de uno escrito por Radicale, en ambos sentidos.
  Los metadatos de colección viven en los `.Radicale.props` propios de
  Radicale (mismas claves, incluido el string separado por comas del
  supported-calendar-component-set).
- **El historial de sync es un directorio oculto**: cada colección guarda en
  `.davcloud-sync/` el listado que hay detrás de sus tokens de sincronización
  (como mucho 100 instantáneas y ninguna de más de 30 días). Radicale no lo
  ve nunca (descarta cualquier nombre que empiece por punto, la misma regla
  que esconde `.Radicale.props`), así que se ignora en un rollback y no forma
  parte de los datos que davcloud sirve.
- **Los nombres que gestiona el servidor están reservados**: un nombre que
  empieza por punto (el `.Radicale.props` propio de cada colección, los ficheros
  `.tmp-*` de las escrituras atómicas) o que acaba en tilde no existe para los
  clientes. Un `PUT` sobre ese nombre responde 400 y `DELETE`/`GET` responden
  404, así que ningún cliente puede romper una colección escribiendo encima de
  sus metadatos o borrándolos. Radicale aplica la misma regla con
  `pathutils.is_safe_filesystem_path_component`.
- **La identidad es una cabecera**: se confía ciegamente en
  `X-Remote-User`, así que el puerto nunca debe ser alcanzable sin el proxy
  autenticador delante. El nombre de la cabecera se puede cambiar con
  `-remote-user-header` / `DAVCLOUD_REMOTE_USER_HEADER` (por defecto
  `X-Remote-User`) porque los proxies de forward-auth no se ponen de acuerdo:
  Authelia y tinyauth emiten `Remote-User`, oauth2-proxy `X-Forwarded-User`,
  el preset de Tailscale de Caddy `Tailscale-User`, y el `forwardAuth` de
  Traefik no sabe renombrar una cabecera. Sea cual sea el nombre, el proxy
  debe sobrescribirla en cada petición: un valor enviado por el cliente no es
  de fiar, y la cabecera por defecto también debe eliminarse cuando se
  configura otra. En modo `-dav-root` el proxy puede quitar los prefijos
  `/caldav`/`/carddav` y marcar el endpoint con `X-Script-Name` (lo que hace el
  proxy de OpenCloud) o reenviar la ruta con el prefijo dentro (Traefik,
  `auth_request` de nginx, `forward_auth` de Caddy): manda la cabecera si está
  y, si no, el prefijo de la ruta, de modo que cualquier front end llega al
  handler correcto. davcloud sigue emitiendo hrefs prefijados, igual que hace
  Radicale.
- **Una base de código, dos roles**: el mismo binario sirve la API DAV y
  (en modo standalone) una pequeña web UI en React. Detrás de OpenCloud las
  apps web son la UI, así que davcloud corre con `-dav-root` y no la sirve.

## Cómo instalarlo

Para compilarlo necesitas Go 1.27.5+ (`npm` solo si quieres la web UI). Sin base
de datos ni dependencias de runtime. Un binario de release o la imagen de
contenedor ya se bastan solos.

**Descargar una release** (las etiquetas van de `0.2` en `0.2`: `v0.2.0`,
`v0.4.0`, ...):

```bash
curl -LO https://github.com/gnacho/davcloud/releases/latest/download/davcloud-linux-amd64
curl -LO https://github.com/gnacho/davcloud/releases/latest/download/davcloud-linux-amd64.sha256
sha256sum -c davcloud-linux-amd64.sha256
chmod +x davcloud-linux-amd64
./davcloud-linux-amd64 -version
```

En máquinas ARM usa `arm64` en lugar de `amd64`.

**Contenedor**:

```bash
mkdir -p davcloud-data
docker run -d --name davcloud \
  --user "$(id -u):$(id -g)" \
  -p 127.0.0.1:5232:5232 \
  -v "$PWD/davcloud-data:/data" \
  ghcr.io/gnacho/davcloud:latest \
  -addr :5232 -data-dir /data -ui-dir /app/ui -dev-user alice
curl -s -o /dev/null -w '%{http_code}\n' -X PROPFIND -H 'Depth: 0' \
  http://127.0.0.1:5232/caldav/
# 207
```

La imagen corre como uid 1000, de ahí `--user` con tus propios ids para que
pueda escribir en el directorio montado. `-dev-user` es el atajo de
desarrollo que se fía de toda petición como ese usuario; en producción la
identidad llega en la cabecera `X-Remote-User` que inyecta el proxy, así que
el puerto no debe ser alcanzable por nadie más.

La imagen de runtime es `gcr.io/distroless/static-debian12` sobre un binario
totalmente estático: sin shell y sin gestor de paquetes, así que `docker exec`
te da un binario que ejecutar, no un intérprete (`docker exec davcloud
davcloud -version` funciona, `sh` no). Las zonas horarias van embebidas en el
binario, de modo que los `TZID` de iCalendar se resuelven sin paquete tzdata.

Detrás de otro proxy de forward-auth, indica la cabecera que usa:

```bash
davcloud -addr 127.0.0.1:5232 -data-dir /data -remote-user-header Remote-User
# o: DAVCLOUD_REMOTE_USER_HEADER=Remote-User davcloud ...
```

El valor por defecto sigue siendo `X-Remote-User`, así que los despliegues
existentes no cambian. Un nombre de cabecera inválido (dos puntos, espacio,
carácter de control) aborta el arranque en vez de dejar todas las peticiones
sin autenticar.

**Compilar**

```bash
git clone https://github.com/gnacho/davcloud && cd davcloud
CGO_ENABLED=0 go build -trimpath \
  -ldflags "-s -w -X main.version=$(git describe --tags --always) -X main.commit=$(git rev-parse --short HEAD) -X main.date=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  -o davcloud ./cmd/server
./davcloud -version
```

**Probarlo standalone** (identidad simulada, sin proxy):

```bash
./davcloud -addr 127.0.0.1:5232 -data-dir ./data -dev-user alice
# en otra terminal: cualquier cliente CalDAV contra http://127.0.0.1:5232/caldav/
```

**Producción detrás de OpenCloud** (el camino probado; runbook completo con
backup y rollback en [deploy/README.md](deploy/README.md)):

1. Haz backup del directorio de datos de Radicale y cambia el servicio
   manteniendo el mismo puerto:

   ```ini
   # /etc/systemd/system/davcloud.service (extracto)
   [Service]
   ExecStart=/usr/local/bin/davcloud -addr 127.0.0.1:5232 -data-dir /var/lib/radicale/collections -dav-root
   User=radicale
   ReadWritePaths=/var/lib/radicale/
   ```

2. Asegúrate de que las rutas del proxy apuntan a él e inyectan la identidad
   (esto es lo que es un `proxy.yaml` de OpenCloud con Radicale, y davcloud
   usa exactamente la misma forma):

   ```yaml
   additional_policies:
     - name: default
       routes:
         - endpoint: /caldav/
           backend: http://127.0.0.1:5232
           remote_user_header: X-Remote-User
           skip_x_access_token: true
           additional_headers:
             - X-Script-Name: /caldav
         - endpoint: /carddav/
           backend: http://127.0.0.1:5232
           remote_user_header: X-Remote-User
           skip_x_access_token: true
           additional_headers:
             - X-Script-Name: /carddav
   ```

3. Verifica (como lo llamaría el proxy, con tu id de usuario real):

   ```bash
   curl -s -X PROPFIND -H 'Depth: 0' \
     -H 'X-Script-Name: /caldav' -H 'X-Remote-User: <id-usuario>' \
     http://127.0.0.1:5232/ | grep -o '<D:href>[^<]*</D:href>'
   # /caldav/<id-usuario>/
   ```

El rollback es un cambio de servicio: para davcloud y arranca Radicale sobre
el mismo volumen (layout y metadatos son byte-compatibles en ambos sentidos).

**Secreto del proxy (recomendado).** La identidad es una cabecera, así que
cualquiera que alcance el puerto puede actuar como cualquier usuario. `-addr`
escucha por defecto en `127.0.0.1:5232`; si davcloud tiene que escuchar en una
red compartida (una red de Docker, por ejemplo), fija además `-proxy-secret`
(o `DAVCLOUD_PROXY_SECRET`) con un valor aleatorio y haz que el proxy lo añada a
cada petición:

```yaml
          additional_headers:
            - X-Script-Name: /caldav
            - X-Davcloud-Proxy-Secret: <el mismo valor aleatorio>
```

Las peticiones sin él reciben 401 (salvo OPTIONS, que no toca datos).

**Avisos push.** Desactivados por defecto. Para activarlos, arranca davcloud con
la URL pública del servidor:

```bash
davcloud -push-url https://cloud.example.com ...   # o DAVCLOUD_PUSH_URL
```

En el proxy de OpenCloud no cambia nada. En el móvil, DAVx5 necesita un
distribuidor de [UnifiedPush](https://unifiedpush.org/users/distributors/), como
ntfy o Sunup. Lo que conviene saber antes de activarlos:

- Sin los avisos, davcloud no hace peticiones hacia fuera. Con ellos envía una
  al servicio push de cada cliente suscrito tras un cambio. El mensaje va
  cifrado para el cliente y solo dice qué colección ha cambiado.
- La dirección del servicio push la da el cliente, así que davcloud solo se
  conecta por https a direcciones públicas y no sigue redirecciones. Si tu
  propio servidor ntfy resuelve a una dirección privada, permítelo con
  `-push-allow-hosts ntfy.example.com` (o `DAVCLOUD_PUSH_ALLOW_HOSTS`).
- Los cambios se agrupan: el mensaje sale tras dos segundos sin cambios, o a los
  quince si no paran de llegar.
- La clave de firma y los registros están en `<volumen>/.davcloud-push/`, junto
  a `collection-root`, donde Radicale no mira. Incluye la clave en
  tus copias de seguridad: sin ella, los clientes tienen que volver a suscribirse.

**Límites** (los valores por defecto están elegidos para coincidir con la
configuración de Radicale):

| Flag | Por defecto | Qué limita |
|---|---|---|
| `-max-request-size` | 100 MiB | el cuerpo de cualquier petición; por encima responde 413 |
| `-max-item-size` | 10 MiB | un objeto de calendario o una vCard, anunciado al cliente como `max-resource-size` |
| `-max-expand` | 10000 | las instancias de recurrencia que un objeto puede expandir al resolver una consulta por rango; por encima, el objeto se compara por sus fechas simples |

Cada uno se puede fijar también por entorno (`DAVCLOUD_MAX_REQUEST_SIZE`,
`DAVCLOUD_MAX_ITEM_SIZE`, `DAVCLOUD_MAX_EXPAND`). El servidor HTTP se construye
con timeouts explícitos (`ReadHeaderTimeout`, `ReadTimeout`, `WriteTimeout`,
`IdleTimeout`, `MaxHeaderBytes`) en vez de con los valores por defecto de Go,
que no pone ninguno.

## Estado

En uso diario como servidor DAV detrás del despliegue de OpenCloud del autor. El
drill de rollback pasó el 18-Oct-2026: Radicale 3.5.3 sirvió el mismo volumen
otra vez, leyó todo lo escrito por davcloud (mismos UID y campos, mismas props
de colección) y no tocó los ficheros, así que volver atrás es un cambio de
servicio. El periodo de soak sigue en marcha, así que es software en desarrollo
activo. La lista de fases y lo que queda está en
[PLAN.md](PLAN.md), y las comprobaciones manuales de antes de cada release, en
[docs/release-testing.md](docs/release-testing.md). Las releases se publican desde tags `v*`: binarios
estáticos para `linux/amd64` y `linux/arm64` con su suma, y una imagen
multi-arch en `ghcr.io/gnacho/davcloud`. Cubierto por 40 tests de Go y 10 de la
web, CI en cada push (test, lint, security, web e imagen de contenedor) y un
ensayo de migración contra una copia de un volumen real de producción. Las
limitaciones conocidas están seguidas como issues: iMIP, compartición de
calendarios, edición de recurrencias en la web.

## Licencia

AGPL-3.0 (ver LICENSE). Dependencias: go-webdav MIT, go-ical MIT, go-vcard
MIT, FullCalendar MIT, ical.js MPL-2.0.
