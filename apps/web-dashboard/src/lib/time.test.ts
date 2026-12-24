import { describe, expect, it } from "vitest";
import { clockText, dateRange, dateText, dayText, fullText, shortText } from "./time";

describe("times are Indian Standard Time", () => {
  it("adds five and a half hours, into the next day and year too", () => {
    expect(fullText("2026-12-19T09:14:33Z")).toBe("19 Dec 2026, 2:44 pm");
    expect(shortText("2026-12-19T09:14:33Z")).toBe("19 Dec, 2:44 pm");
    expect(fullText("2026-12-31T18:30:00Z")).toBe("1 Jan 2027, 12:00 am");
    expect(shortText("2026-12-19T14:44:00+05:30")).toBe("19 Dec, 2:44 pm");
    expect(dateText("2026-12-19T18:29:59Z")).toBe("19 Dec 2026");
    expect(dateText("2026-12-19T18:30:00Z")).toBe("20 Dec 2026");
    expect(clockText(Date.UTC(2026, 11, 24, 6, 30))).toBe("12:00 pm");
    const t = Date.UTC(2026, 11, 24, 20, 5);
    expect([dayText(t), clockText(t)]).toEqual(["25 Dec", "1:35 am"]);
  });

  it("the platform's day keeps its date: it starts at 5:30 am", () => {
    const day = Date.UTC(2026, 11, 24);
    expect([dayText(day), clockText(day), dateText("2026-12-24T00:00:00Z")]).toEqual(["24 Dec", "5:30 am", "24 Dec 2026"]);
    expect(dateRange("2026-12-01", "2026-12-07")).toBe("1 Dec 2026 – 7 Dec 2026");
    expect(dateRange("2026-12-01", "2026-12-01")).toBe("1 Dec 2026");
  });

  it("a text that is not a time stays as it is", () => {
    expect([fullText("soon"), shortText("soon"), dateText("soon")]).toEqual(["soon", "soon", "soon"]);
    expect([dayText(NaN), clockText(NaN)]).toEqual(["", ""]);
  });
});
