// Every time on the pages is Indian Standard Time (UTC+05:30, no summer
// time). The API sends and takes UTC, and a day of the platform's (results,
// archive, jobs) runs from midnight to midnight UTC: 5:30 am to 5:30 am IST.

export const IST_OFFSET_MS = 5.5 * 3_600_000;

/** At the end of every page. */
export const TIME_NOTE = "All times are in Indian Standard Time (IST). Each day begins at 5:30 am.";
export const LAST_DAY_PROBLEM = "The end date has not begun yet. Each day begins at 5:30 am IST.";

const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

/** "2026-12-24T14:45:00.000" in IST, or null when `time` is not a time. */
function ist(time: string | number): string | null {
  const d = new Date((typeof time === "number" ? time : Date.parse(time)) + IST_OFFSET_MS);
  return Number.isNaN(d.getTime()) ? null : d.toISOString().slice(0, -1);
}

/** "24 Dec" from "2026-12-24…". */
const day = (text: string): string => `${Number(text.slice(8, 10))} ${MONTHS[Number(text.slice(5, 7)) - 1]}`;

/** "2:45 pm" from "…T14:45…". */
function clock(text: string): string {
  const hour = Number(text.slice(11, 13));
  return `${hour % 12 || 12}:${text.slice(14, 16)} ${hour < 12 ? "am" : "pm"}`;
}

/** "24 Dec 2026, 2:45 pm"; a text that is not a time stays as it is. */
export function fullText(iso: string): string {
  const t = ist(iso);
  return t ? `${day(t)} ${t.slice(0, 4)}, ${clock(t)}` : iso;
}

/** "24 Dec, 2:45 pm". */
export function shortText(iso: string): string {
  const t = ist(iso);
  return t ? `${day(t)}, ${clock(t)}` : iso;
}

/** "24 Dec 2026"; also for a day of the platform's ("2026-12-24"), which begins on that date in India. */
export function dateText(iso: string): string {
  const t = ist(iso);
  return t ? `${day(t)} ${t.slice(0, 4)}` : iso;
}

/** "1 Dec 2026 – 7 Dec 2026"; one day alone is written once. */
export const dateRange = (from: string, to: string): string => (from === to ? dateText(from) : `${dateText(from)} – ${dateText(to)}`);

/** "24 Dec". */
export function dayText(t: number): string {
  const text = ist(t);
  return text ? day(text) : "";
}

/** "2:45 pm". */
export function clockText(t: number): string {
  const text = ist(t);
  return text ? clock(text) : "";
}
