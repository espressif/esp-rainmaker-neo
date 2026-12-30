/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { Outlet, useLocation } from "@tanstack/react-router";
import { OtaJobsList } from "./_components/ota-jobs-list";

const OTA_JOBS_ROOT_PATHS = new Set(["/home/ota/jobs", "/home/ota/jobs/"]);

function OtaJobs() {
  const location = useLocation();

  // This route stays mounted under its child routes. The list is not: its search box cannot be given a starting text, so a search kept across a job's page would filter the list under an empty box.
  if (!OTA_JOBS_ROOT_PATHS.has(location.pathname)) {
    return <Outlet />;
  }

  return <OtaJobsList />;
}

export default OtaJobs;
