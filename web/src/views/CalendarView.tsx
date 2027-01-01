import { forwardRef, useCallback, useEffect, useImperativeHandle, useMemo, useRef, useState } from "react";
import FullCalendar from "@fullcalendar/react";
import dayGridPlugin from "@fullcalendar/daygrid";
import timeGridPlugin from "@fullcalendar/timegrid";
import interactionPlugin from "@fullcalendar/interaction";
import type { DAVCalendar } from "tsdav";
import { loadCalendarObjects, saveEventObject, removeEventObject } from "../lib/dav";
import { buildEventICS, editEventICS, expandICS, NO_TITLE, type Ev } from "../lib/ics";
import { Btn, Field, FormError, Modal, Spinner, useSubmit } from "../components/ui";

// Paleta de colores de Google Calendar
const PALETTE = [
  "#7986cb", "#33b679", "#8e24aa", "#e67c73",
  "#f6c026", "#f5511d", "#039be5", "#616161",
];

const addDays = (d: Date, n: number) => new Date(d.getFullYear(), d.getMonth(), d.getDate() + n);

// A date on its own would be read as midnight UTC, the day before in America.
// Null while the field is empty or half written.
function fromInput(value: string, allDay: boolean): Date | null {
  const d = new Date(allDay ? `${value}T00:00` : value);
  return Number.isNaN(d.getTime()) ? null : d;
}

export interface CalApi {
  today(): void;
  prev(): void;
  next(): void;
  gotoDate(d: Date): void;
}

interface Draft {
  existing: Ev | null;
  title: string;
  start: Date;
  end: Date;
  allDay: boolean;
}

const CalendarView = forwardRef(function CalendarView(
  {
    calendars,
    visible,
    onChanged,
    onTitleChange,
    createSignal,
  }: {
    calendars: DAVCalendar[];
    visible: Set<string>;
    onChanged: () => void;
    onTitleChange: (t: string) => void;
    createSignal: number;
  },
  ref: React.Ref<CalApi>
) {
  const [events, setEvents] = useState<Ev[]>([]);
  const [loading, setLoading] = useState(true);
  const [draft, setDraft] = useState<Draft | null>(null);
  const { busy, error, submit, reset } = useSubmit();
  const range = useRef<{ start: Date; end: Date }>({ start: new Date(), end: new Date() });
  const calRef = useRef<FullCalendar>(null);

  useImperativeHandle(ref, () => ({
    today: () => calRef.current?.getApi().today(),
    prev: () => calRef.current?.getApi().prev(),
    next: () => calRef.current?.getApi().next(),
    gotoDate: (d: Date) => calRef.current?.getApi().gotoDate(d),
  }));

  const colorOf = useCallback(
    (url: string) => {
      const idx = calendars.findIndex((c) => url.startsWith(c.url));
      return PALETTE[((idx % PALETTE.length) + PALETTE.length) % PALETTE.length];
    },
    [calendars]
  );

  const reload = useCallback(async () => {
    const { start, end } = range.current;
    const out: Ev[] = [];
    for (const cal of calendars) {
      if (!visible.has(cal.url)) continue;
      const objs = await loadCalendarObjects(cal);
      for (const o of objs) {
        out.push(...expandICS(o.data, { url: o.url, etag: o.etag }, start, end, colorOf(o.url)));
      }
    }
    setEvents(out);
    setLoading(false);
  }, [calendars, visible, colorOf]);

  useEffect(() => {
    setLoading(true);
    reload().catch(() => setLoading(false));
  }, [reload]);

  useEffect(() => {
    if (createSignal > 0) {
      const now = new Date();
      openCreate(new Date(now.getFullYear(), now.getMonth(), now.getDate(), now.getHours() + 1), false);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [createSignal]);

  const fcEvents = useMemo(
    () =>
      events.map((e) => ({
        id: e.key,
        title: e.title,
        start: e.start,
        end: e.end,
        allDay: e.allDay,
        backgroundColor: e.color,
        borderColor: "transparent",
        extendedProps: { ev: e },
      })),
    [events]
  );

  function openCreate(start: Date, allDay: boolean) {
    const end = allDay ? addDays(start, 1) : new Date(start.getTime() + 3600 * 1000);
    open({ existing: null, title: "", start, end, allDay });
  }

  // After a refused write, what is on screen may be out of date.
  const close = () => {
    setDraft(null);
    if (error) reload().catch(() => {});
  };

  function open(d: Draft) {
    reset();
    setDraft(d);
  }

  const series = !!draft?.existing?.recurring;
  // An all-day event lasts at least a day, and its end is the day after.
  const valid = !!draft && (draft.allDay ? draft.end > draft.start : draft.end >= draft.start);

  const save = submit(async () => {
    if (!draft || series || !valid) return;
    const cal = calendars.find((c) =>
      draft.existing ? draft.existing.url.startsWith(c.url) : visible.has(c.url)
    ) ?? calendars.find((c) => visible.has(c.url));
    if (!cal) return;
    const ics = draft.existing ? editEventICS(draft.existing.raw, draft) : buildEventICS(draft);
    await saveEventObject(
      cal,
      draft.existing ? { url: draft.existing.url, etag: draft.existing.etag } : null,
      ics
    );
    setDraft(null);
    await reload();
    onChanged();
  });

  const remove = submit(async () => {
    if (!draft?.existing) return;
    const cal = calendars.find((c) => draft.existing!.url.startsWith(c.url));
    if (!cal) return;
    await removeEventObject(cal, draft.existing.url, draft.existing.etag);
    setDraft(null);
    await reload();
    onChanged();
  });

  const toLocalInput = (d: Date, allDay: boolean) => {
    const pad = (n: number) => String(n).padStart(2, "0");
    const ymd = `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
    return allDay ? ymd : `${ymd}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
  };

  return (
    <div className="h-full">
      {loading && events.length === 0 ? (
        <Spinner text="Cargando calendarios…" />
      ) : (
        <FullCalendar
          ref={calRef}
          plugins={[dayGridPlugin, timeGridPlugin, interactionPlugin]}
          initialView="dayGridMonth"
          headerToolbar={false}
          locale="es"
          height="100%"
          events={fcEvents}
          nowIndicator
          selectable
          dayMaxEventRows={4}
          datesSet={(a) => {
            range.current = { start: a.start, end: a.end };
            onTitleChange(a.view.title);
            reload().catch(() => {});
          }}
          dateClick={(a) => openCreate(a.date, a.allDay)}
          select={(a) => open({ existing: null, title: "", start: a.start, end: a.end ?? a.start, allDay: a.allDay })}
          eventClick={(a) => {
            const ev = (a.event.extendedProps as any).ev as Ev;
            open({ existing: ev, title: ev.title === NO_TITLE ? "" : ev.title, start: ev.start, end: ev.end, allDay: ev.allDay });
          }}
        />
      )}

      {draft && (
        <Modal title={draft.existing ? "Editar evento" : "Nuevo evento"} onClose={close}>
          <div className="space-y-3">
            <Field
              label="Título"
              autoFocus
              value={draft.title}
              onChange={(e) => setDraft({ ...draft, title: e.target.value })}
              onKeyDown={(e) => e.key === "Enter" && !busy && save()}
              disabled={series}
              placeholder="Añadir título"
            />
            <div className="grid grid-cols-2 gap-3">
              <Field
                label={draft.allDay ? "Día" : "Inicio"}
                type={draft.allDay ? "date" : "datetime-local"}
                value={toLocalInput(draft.start, draft.allDay)}
                onChange={(e) => {
                  const start = fromInput(e.target.value, draft.allDay);
                  if (start) setDraft({ ...draft, start });
                }}
                disabled={series}
              />
              <Field
                label="Fin"
                type={draft.allDay ? "date" : "datetime-local"}
                value={toLocalInput(draft.allDay ? addDays(draft.end, -1) : draft.end, draft.allDay)}
                onChange={(e) => {
                  const end = fromInput(e.target.value, draft.allDay);
                  if (end) setDraft({ ...draft, end: draft.allDay ? addDays(end, 1) : end });
                }}
                disabled={series}
              />
            </div>
            {series && (
              <p className="text-xs text-[#e37400] bg-[#fef7e0] border border-[#feefc3] rounded-lg px-3 py-2">
                Este evento se repite y aquí solo se puede consultar. Edítalo desde otro cliente. Eliminar borra la serie entera.
              </p>
            )}
            <FormError text={valid ? error : "El fin es anterior al inicio."} />
            <div className="flex items-center justify-between pt-2">
              <div>{draft.existing && <Btn variant="danger" onClick={remove} disabled={busy}>{series ? "Eliminar la serie" : "Eliminar"}</Btn>}</div>
              <div className="flex gap-2">
                <Btn onClick={close}>Cancelar</Btn>
                {!series && <Btn variant="primary" onClick={save} disabled={busy || !valid}>Guardar</Btn>}
              </div>
            </div>
          </div>
        </Modal>
      )}
    </div>
  );
});

export default CalendarView;
