import { expect, test } from "bun:test";
import { chunk, runPool } from "./upload";

test("chunk splits into batches of at most n", () => {
  expect(chunk([1, 2, 3, 4, 5], 2)).toEqual([[1, 2], [3, 4], [5]]);
  expect(chunk([], 3)).toEqual([]);
});

test("runPool respects the limit and survives a throwing item", async () => {
  let inFlight = 0;
  let peak = 0;
  const done: number[] = [];
  await runPool([1, 2, 3, 4, 5, 6], 2, async (n) => {
    inFlight++;
    peak = Math.max(peak, inFlight);
    await new Promise((r) => setTimeout(r, 5));
    inFlight--;
    if (n === 2) throw new Error("boom");
    done.push(n);
  });
  expect(peak).toBe(2);
  expect(done.sort()).toEqual([1, 3, 4, 5, 6]); // the failure did not stall the queue
});
