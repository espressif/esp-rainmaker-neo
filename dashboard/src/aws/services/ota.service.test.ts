/*
 * SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { beforeEach, describe, expect, it, vi } from "vitest";
import {
  ListJobExecutionsForThingCommand,
  ListJobsCommand,
  type ListJobsCommandInput,
} from "@aws-sdk/client-iot";
import { OTA_JOB_PREFIX, searchOTAJobs } from "./ota.service";

const AWS_PAGE_SIZE = 250;
const PAGE_SIZE = 10;
const NODE_ID = "node-1";

/** AWS IoT Jobs as the search reads it: jobs listed 250 per call, and the job IDs sent to each node. */
const iot = {
  jobIds: [] as string[],
  jobIdsByNode: new Map<string, string[]>(),
  listJobsInputs: [] as ListJobsCommandInput[],

  send(command: unknown) {
    if (command instanceof ListJobsCommand) {
      this.listJobsInputs.push(command.input);
      const start = Number(command.input.nextToken ?? 0);
      const end = start + AWS_PAGE_SIZE;
      return Promise.resolve({
        jobs: this.jobIds.slice(start, end).map((jobId) => ({ jobId })),
        nextToken: end < this.jobIds.length ? String(end) : undefined,
      });
    }
    if (command instanceof ListJobExecutionsForThingCommand) {
      const thingName = command.input.thingName ?? "";
      if (!/^[a-zA-Z0-9:_-]{1,128}$/.test(thingName)) {
        return Promise.reject(new Error(`Value '${thingName}' at 'thingName' failed to satisfy constraint`));
      }
      // AWS IoT answers an unknown thing with an empty list (seen on a live account), not ResourceNotFoundException.
      const jobIds = this.jobIdsByNode.get(thingName) ?? [];
      return Promise.resolve({
        executionSummaries: jobIds.map((jobId) => ({ jobId })),
      });
    }
    return Promise.reject(new Error("unexpected command"));
  },
};

vi.mock("./client", () => ({ getIoTClient: () => iot }));
vi.mock("./s3-client", () => ({ getS3Client: vi.fn() }));

const jobId = (name: string) => `${OTA_JOB_PREFIX}${name}`;

/** `count` jobs named fw-0, fw-1, … with every `lampEvery`-th one named Lamp-<n>. */
function storeJobs(count: number, lampEvery: number) {
  iot.jobIds = Array.from({ length: count }, (_, index) =>
    jobId(index % lampEvery === 0 ? `Lamp-${index}` : `fw-${index}`),
  );
}

const lampJobIds = () => iot.jobIds.filter((id) => id.includes("Lamp"));

/** Every page of a search, as the table would walk them with "Next". */
async function searchAllPages(searchValue: string) {
  const pages: string[][] = [];
  let nextToken: string | undefined;
  do {
    const page = await searchOTAJobs({
      searchField: "jobName",
      searchValue,
      pageSize: PAGE_SIZE,
      nextToken,
    });
    pages.push(page.jobs.map((job) => job.jobId ?? ""));
    // A search that stops advancing would loop here forever.
    expect(pages.length).toBeLessThanOrEqual(iot.jobIds.length);
    nextToken = page.nextToken;
  } while (nextToken);
  return pages;
}

beforeEach(() => {
  iot.jobIds = [];
  iot.jobIdsByNode.clear();
  iot.listJobsInputs = [];
});

describe("searchOTAJobs by name", () => {
  it("finds a job that is not in the first 250", async () => {
    storeJobs(600, 1000);
    iot.jobIds[590] = jobId("Kitchen-v2");

    const page = await searchOTAJobs({ searchField: "jobName", searchValue: "kitchen", pageSize: PAGE_SIZE });

    expect(page.jobs.map((job) => job.jobId)).toEqual([jobId("Kitchen-v2")]);
    expect(page.nextToken).toBeUndefined();
  });

  it("matches text anywhere in the name in any case, and a pasted full job ID", async () => {
    iot.jobIds = [jobId("Lamp-v2"), jobId("fan-v1")];

    for (const searchValue of ["lamp", "MP-V", jobId("Lamp-v2"), "afr_ota-lamp"]) {
      const page = await searchOTAJobs({ searchField: "jobName", searchValue, pageSize: PAGE_SIZE });
      expect(page.jobs.map((job) => job.jobId)).toEqual([jobId("Lamp-v2")]);
    }
  });

  it("does not match on the AFR_OTA- prefix every job carries, but lists every job for the prefix alone", async () => {
    iot.jobIds = [jobId("Lamp-v2"), jobId("fan-v1")];

    const byPartOfPrefix = await searchOTAJobs({ searchField: "jobName", searchValue: "ota", pageSize: PAGE_SIZE });
    const byPrefix = await searchOTAJobs({ searchField: "jobName", searchValue: OTA_JOB_PREFIX, pageSize: PAGE_SIZE });

    expect(byPartOfPrefix.jobs).toEqual([]);
    expect(byPrefix.jobs).toHaveLength(2);
  });

  it("pages through the matches without repeating or skipping one", async () => {
    storeJobs(600, 7);

    const pages = await searchAllPages("lamp");

    expect(pages.flat()).toEqual(lampJobIds());
    expect(pages.slice(0, -1).every((page) => page.length === PAGE_SIZE)).toBe(true);
  });

  it("gives no next page when the last match fills the page", async () => {
    storeJobs(600, 1000);
    iot.jobIds.splice(0, PAGE_SIZE, ...Array.from({ length: PAGE_SIZE }, (_, index) => jobId(`Lamp-${index}`)));

    const pages = await searchAllPages("lamp");

    expect(pages).toHaveLength(1);
    expect(pages[0]).toHaveLength(PAGE_SIZE);
  });

  it("sends the dropdown filters with every read of the job list", async () => {
    storeJobs(600, 1000);

    await searchOTAJobs({
      searchField: "jobName",
      searchValue: "none",
      pageSize: PAGE_SIZE,
      status: "IN_PROGRESS",
      targetSelection: "SNAPSHOT",
      thingGroupName: "floor-1",
    });

    expect(iot.listJobsInputs).toHaveLength(3);
    for (const input of iot.listJobsInputs) {
      expect(input).toMatchObject({ status: "IN_PROGRESS", targetSelection: "SNAPSHOT", thingGroupName: "floor-1" });
    }
  });
});

describe("searchOTAJobs by node", () => {
  it("keeps only the jobs sent to that node, wherever they are in the list", async () => {
    storeJobs(600, 1000);
    iot.jobIdsByNode.set(NODE_ID, [iot.jobIds[3], iot.jobIds[400]]);

    const page = await searchOTAJobs({ searchField: "nodeId", searchValue: NODE_ID, pageSize: PAGE_SIZE });

    expect(page.jobs.map((job) => job.jobId)).toEqual([iot.jobIds[3], iot.jobIds[400]]);
  });

  it("gives no jobs for a node AWS IoT does not know, without reading the job list", async () => {
    storeJobs(600, 1000);

    const page = await searchOTAJobs({ searchField: "nodeId", searchValue: "no-such-node", pageSize: PAGE_SIZE });

    expect(page.jobs).toEqual([]);
    expect(iot.listJobsInputs).toHaveLength(0);
  });

  it("gives no jobs for text that cannot be a Node ID, which AWS IoT would refuse", async () => {
    storeJobs(3, 1000);

    for (const searchValue of ["a b", "node.1", "n".repeat(129)]) {
      const page = await searchOTAJobs({ searchField: "nodeId", searchValue, pageSize: PAGE_SIZE });
      expect(page.jobs).toEqual([]);
    }
  });
});
