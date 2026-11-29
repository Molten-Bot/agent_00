const taskStartReceiptPath = "/api/task-starts/";

async function readTaskStartResponse(response) {
  const body = await response.json().catch(() => null);
  if (!response.ok || body?.ok === false) {
    const error = new Error(body?.error || `submit http ${response.status}`);
    error.status = response.status;
    error.body = body;
    throw error;
  }
  return body;
}

function taskStartRequestID(body) {
  return typeof body?.request_id === "string" ? body.request_id.trim() : "";
}

async function requestTaskStart(endpoint, source, payload) {
  const response = await fetch(endpoint, {
    method: "POST",
    headers: { "Content-Type": "application/json", "X-Agent-Task-Source": source, Prefer: "respond-async" },
    body: payload,
  });
  // Location still identifies the receipt when the accepted response body is lost.
  const location = response.headers.get("Location") || "";
  if (response.status === 202 && location.startsWith(taskStartReceiptPath)) {
    const receipt = location.slice(taskStartReceiptPath.length);
    if (/^[a-z0-9_-]+$/i.test(receipt)) {
      void response.body?.cancel().catch(() => {});
      return { submission_id: receipt };
    }
  }
  const body = await readTaskStartResponse(response);
  const receipt = body?.submission_id;
  if (typeof receipt === "string" && receipt.trim()) {
    return { submission_id: receipt };
  }
  const requestID = taskStartRequestID(body);
  if (!requestID || body?.pending === true) {
    throw new Error("No task ID or start receipt returned. Check Current Work for the result.");
  }
  return { request_id: requestID };
}

async function waitForTaskStart(receipt) {
  while (true) {
    try {
      const response = await fetch(taskStartReceiptPath + encodeURIComponent(receipt), {
        cache: "no-store",
        signal: AbortSignal.timeout(10000),
      });
      const body = await readTaskStartResponse(response);
      const requestID = taskStartRequestID(body);
      if (response.status !== 202 && body?.pending !== true && requestID) return requestID;
    } catch (error) {
      // A recorded submission failure is final. Connection and gateway errors
      // can leave the original submission in progress.
      if (error.body?.pending === false ||
          (error.status && error.status !== 408 && error.status !== 429 && error.status < 500)) throw error;
    }
    await new Promise((resolve) => window.setTimeout(resolve, 1000));
  }
}
