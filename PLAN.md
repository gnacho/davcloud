# PLAN - davcloud: de esqueleto a reemplazo de Radicale

Objetivo: sustituir Radicale (binario + systemd en un contenedor) por davcloud
sin que DAVx⁵, Thunderbird, iOS ni las extensiones web (opencloud-agenda,
opencloud-contacts) noten la diferencia.

Estado al 6-Dic-2026: **fases 0-4 y 6 completadas** (issues #1-#9, #21 y #43
cerrados; davcloud es el servidor DAV de producción desde el 17-Oct) y **fase 5
en curso** (soak en marcha, sin datos reales todavía; el **drill de rollback
pasó el 18-Oct-2026**, issue #22). Última release: **`v0.4.0`** (6-Dic-2026,
commit `e0222d2`), desplegada en producción como artefacto publicado. El
despliegue propio **no usa Docker**: binario estático + systemd (ver
`deploy/README.md`); la imagen de contenedor existe para quien prefiera ese
camino. Repo público desde el 18-Oct-2026, licencia AGPL-3.0.

## Hecho

- **Fase 0 - compila y responde** (PR #2): `go.mod`/`go.sum` contra versiones
  reales, API v0.7 correcta (`webdav.NewHTTPError`, `AddressObject.Card`,
  `Put*Object` con precondiciones), PROPFIND bien formado, PUT/GET/DELETE.
- **Fase 1 - robustez y paridad del layout** (PR #2): escrituras atómicas
  (temp + fsync + rename), `If-Match`/`If-None-Match` conformes (412), ETag
  canónico, y `internal/dav`: handler propio con el layout plano de Radicale
  (go-webdav deduce el tipo por número de segmentos y espera un nivel más).
- **PROPPATCH** (PR #10): rename, `calendar-color`, props de cliente con las
  claves canónicas de Radicale, atomicidad RFC 4918.
- **Items byte a byte** (PR #11): PUT/GET propios; el disco queda idéntico a
  lo que envía el cliente (como hace Radicale); Content-Type validado por
  parseo, no por cabecera. Entonces el UID tenía que ser el nombre del
  recurso, regla que v0.4.0 sustituyó por la de Radicale (ver abajo).
- **sync-collection** (PR #12): RFC 6578 con la semántica honesta del
  multifilesystem (token = ctag; token viejo/vacío → full sync). v0.4.0
  cambió esa semántica para propagar bajas (ver abajo).
- **Recurrencias** (PR #13): caracterización: go-webdav YA expande
  RRULE/RDATE/EXDATE en los time-ranges; tolerancia a RRULE rotas (fallback a
  evento simple) y TZID sin VTIMEZONE verificado.
- **Contrato real de producción** (PR #15): verificado read-only contra el
  despliegue real: el proxy elimina el prefijo y manda `X-Script-Name`
  (→ modo `-dav-root`); el `.Radicale.props` real guarda el component-set
  como string (→ formato compatible en ambos sentidos).
- **Extras**: CI de 4 jobs (PR #25), binario versionado (PR #26), README
  bilingüe (PR #17), licencia AGPL-3.0 (PR #14), sin Docker (PR #27).
- **Fase 4 - migración de producción** (issue #21, 17-Oct-2026): swap de
  systemd en el contenedor según `deploy/README.md`, con backup previo,
  verificado con la UI y con DAV por curl (PROPFIND con hrefs prefijados,
  sync-collection, ciclo PUT/GET/DELETE). Radicale queda parado y deshabilitado.
- **Web UI**: vCard 3.0 al escribir y tests de los helpers (PR #30), vista de
  tarjetas y arreglos de la libreta (PRs #21, #33).
- **Ensayo de migración en seco**: copia real del volumen de producción
  montada en davcloud: lectura, escritura byte a byte y sync verificados con
  dos usuarios reales. El original quedó intacto.
- **Drill de rollback** (issue #22, 18-Oct-2026, sobre el volumen de
  producción): Radicale 3.5.3 arrancado sobre los mismos datos, con los 5 items
  servidos con el mismo UID y el mismo conjunto de campos, las props de
  colección leídas y ninguno de los items borrados reapareciendo; vuelta a
  davcloud con los items byte a byte intactos (Radicale solo añade su
  `.Radicale.cache/item/`).
- **Endurecimiento** (issues #38 y #39, 18-Oct-2026): los nombres gestionados
  por el servidor quedan fuera del alcance de los clientes DAV (404 al leer,
  400 al escribir, la misma semántica que Radicale) y hay límites explícitos de
  tamaño (petición y objeto, con `max-resource-size` anunciado y timeouts de
  HTTP); el tope de expansión de recurrencias deja acotadas las consultas
  patológicas (un `calendar-query` `SECONDLY` que antes no terminaba en 25 s
  responde 207 en 0,0016 s). Desplegado en producción el mismo día, con el
  rechazo verificado en vivo.
- **Fase 6 - distribución** (issue #43, 18-Oct-2026): release `v0.2.0` con
  binarios estáticos `linux/amd64` y `linux/arm64` (y su `sha256`) e imagen
  multi-arch pública en `ghcr.io/gnacho/davcloud`, verificados descargando el
  asset y tirando del registro sin credenciales. El `Dockerfile` ya no depende
  de `go mod tidy` y sella la versión por build args; la CI construye la imagen
  en cada push y cada PR. Versiones de `0.2` en `0.2`.

## Diciembre 2026: revisión de conformidad y concurrencia (v0.4.0)

Una revisión sobre `main` encontró defectos de conformidad, concurrencia y sync,
y dos funciones anunciadas pero sin implementar. Todo entró en `v0.4.0`
(6-Dic-2026), desplegado en producción como artefacto de la release.

- **sync-collection de verdad**: el token era solo el hash del listado actual y
  cualquier otro token recibía el listado completo como si fuera el delta, así
  que las bajas (404) no se propagaban nunca entre dispositivos. Ahora cada
  token guarda su listado (`nombre -> ETag`) en `.davcloud-sync/` dentro de la
  colección (100 instantáneas, 30 días) y un token desconocido responde 403
  `DAV:valid-sync-token`, que hace que el cliente rehaga el sync una vez. El
  directorio oculto lo ignora Radicale (descarta cualquier nombre que empiece
  por punto), así que el rollback sigue siendo válido.
- **Concurrencia**: PUT, DELETE y PROPPATCH toman un lock por colección entre
  la comprobación y la escritura. Antes dos clientes podían pasar ambos
  `If-Match` y el segundo pisaba al primero en silencio. Las colecciones por
  defecto se crean con rename atómico y MKCALENDAR de un nombre existente
  falla en vez de sobrescribir.
- **Reglas de UID de Radicale**: el nombre del recurso ya no tiene que ser el
  UID; un UID repetido o cambiado responde 409 `DAV:no-uid-conflict`. PUT de
  un objeto existente responde 204, y DELETE respeta `If-Match` (412).
- **Conformidad DAV**: todos los prefijos de namespace se declaran (un
  PROPFIND de `calendar-home-set` y `addressbook-home-set` juntos devolvía XML
  mal formado) y las propiedades sin namespace ya no salen con
  `xmlns:ns0=""`. MKCALENDAR y MKCOL extendido guardan las propiedades de
  creación (component set, color, descripción, timezone). `free-busy-query`
  queda implementado, que estaba anunciado en `supported-report-set` y
  respondía 400.
- **Límites y exposición**: el presupuesto de expansión de recurrencias se
  cuenta desde DTSTART (un `SECONDLY` de 1970 costaba ~1.8e9 iteraciones por
  REPORT). `-addr` escucha en `127.0.0.1:5232` por defecto y `-proxy-secret`
  añade un segundo factor por cabecera para cuando haya que escuchar en una red
  compartida.
- **Distribución**: la imagen de runtime pasa a `gcr.io/distroless/static`
  (sin shell, sin gestor de paquetes, zonas horarias embebidas en el binario)
  y las releases publican SBOM y provenance. Toolchain en Go 1.27.5, que es lo
  mínimo que no arrastra los avisos de `net/http` corregidos en 1.27.2/1.27.4
  ni los de `encoding/json` y `net/http2` corregidos en 1.27.5.

## Pendiente (issues)

- **#22 - Fase 5: soak + drill de rollback** (soak en curso desde el 17-Oct:
  davcloud es el único servidor DAV; el drill ya pasó el 18-Oct-2026, ver
  arriba). El volumen sigue con datos de prueba, así que falta uso diario real
  y, solo entonces, borrar esos items y retirar Radicale del contenedor.
- **Edición de recurrencias en la web UI**: sigue siendo un TODO documentado
  en `web/src/lib/ics.ts` (hoy la UI solo edita eventos no recurrentes).
- **Fase 7 - paridad extendida (opcional, por necesidad)**: iMIP
  (invitaciones por email) y compartición de calendarios (requiere ACLs que
  el proxy no proporciona). Radicale tampoco cubre bien ninguno de los dos.
  `-proxy-secret` cubre la parte de autenticación del proxy que iMIP necesitará
  para el envío saliente, pero no hay cliente SMTP todavía.

## Regla de oro

Cada fase termina con un criterio de salida observable. Nada de "debería
funcionar": o DAVx⁵ lo muestra, o la fase no ha terminado.
