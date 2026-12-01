import type { ModuleUI } from "@magpie/extension-sdk/ui";
import { bindings, ZcodeControl } from "./control.js";

const resetFields = {
  FIVE_HOUR: "available_five_hour_resets",
  WEEK: "available_week_resets",
} as const;

type ResetWindow = keyof typeof resetFields;
type ResetInventory = { writable: boolean; pending: boolean; deadlines: Record<ResetWindow, number[]> };

const record = (value: unknown): Record<string, unknown> | undefined =>
  value && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : undefined;

function resetInventory(value: unknown): ResetInventory {
  const summary = record(value);
  const status = record(summary?.status);
  if (typeof summary?.writable !== "boolean" || typeof summary.pending !== "boolean" || !status) {
    throw new Error("Некорректное состояние сбросов");
  }
  const deadlines = (window: ResetWindow) => {
    const entries = status[resetFields[window]];
    if (!Array.isArray(entries) || entries.length > 4096) throw new Error("Некорректный список сбросов");
    return entries.map((entry) => {
      const expires = record(entry)?.expire_at;
      if (typeof expires !== "number" || !Number.isSafeInteger(expires) || expires <= 0 || expires > 8.64e15) {
        throw new Error("Некорректный срок действия сброса");
      }
      return expires;
    }).sort((a, b) => a - b);
  };
  return { writable: summary.writable, pending: summary.pending, deadlines: {
    FIVE_HOUR: deadlines("FIVE_HOUR"), WEEK: deadlines("WEEK"),
  } };
}

export function mountControlPage(
  document: Document,
  backend: ModuleUI["backend"],
  confirmWrite: (message: string) => boolean | Promise<boolean>,
): {
  ready: Promise<void>;
  reload: () => Promise<void>;
  selection: () => ReturnType<ZcodeControl["snapshot"]>["selected"];
  dispose: () => void;
} {
  const element = <T extends HTMLElement>(id: string): T => {
    const value = document.getElementById(id);
    if (!value) throw new Error(`Missing control element: ${id}`);
    return value as T;
  };
  const account = element<HTMLSelectElement>("account");
  const reload = element<HTMLButtonElement>("reload");
  const plan = element<HTMLInputElement>("plan");
  const window = element<HTMLSelectElement>("reset-window");
  const inventoryStatus = element<HTMLParagraphElement>("reset-inventory-status");
  const inventoryRows = {
    FIVE_HOUR: element<HTMLElement>("reset-five-hour"),
    WEEK: element<HTMLElement>("reset-week"),
  };
  const deadlineFormat = new Intl.DateTimeFormat("ru-RU", {
    year: "numeric", month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", timeZoneName: "short",
  });
  const status = element<HTMLParagraphElement>("status");
  const output = element<HTMLPreElement>("output");
  const nativeSession = element<HTMLInputElement>("native-session");
  const nativeCommand = element<HTMLInputElement>("native-command");
  const nativeModel = element<HTMLInputElement>("native-model");
  const nativeReasoning = element<HTMLInputElement>("native-reasoning");
  const nativeText = element<HTMLTextAreaElement>("native-text");
  const nativeStop = element<HTMLButtonElement>("native-stop");
  const nativeStatus = element<HTMLParagraphElement>("native-status");
  const actions = {
    executions: element<HTMLButtonElement>("executions"),
    billing: element<HTMLButtonElement>("billing"),
    resets: element<HTMLButtonElement>("resets"),
    offers: element<HTMLButtonElement>("offers"),
    checkin: element<HTMLButtonElement>("checkin"),
    claim: element<HTMLButtonElement>("claim"),
    reset: element<HTMLButtonElement>("reset"),
    resetOpportunity: element<HTMLButtonElement>("reset-opportunity"),
    resetReconcile: element<HTMLButtonElement>("reset-reconcile"),
    resetAcknowledge: element<HTMLButtonElement>("reset-ack"),
    resetResolve: element<HTMLButtonElement>("reset-resolve"),
    opportunityResolve: element<HTMLButtonElement>("opportunity-resolve"),
    nativeRun: element<HTMLButtonElement>("native-run"),
  };
  const control = new ZcodeControl(backend);
  const listeners: Array<() => void> = [];
  let pending = false;
  let disposed = false;
  let nativeActive = false;
  let nativeStopping = false;
  const cancelled = Symbol("cancelled");
  const inventoryUnavailable = Symbol("inventory unavailable");
  let resetDetails: unknown;
  let inventory: ResetInventory | "loading" | "failed" | undefined;
  let expiryTimer: number | undefined;
  const clock = document.defaultView;
  const windows = ["FIVE_HOUR", "WEEK"] as const;
  const isResetWindow = (value: string): value is ResetWindow => value === "FIVE_HOUR" || value === "WEEK";
  const canSpend = (value: string) => isResetWindow(value) && typeof inventory === "object" &&
    inventory.writable && !inventory.pending && inventory.deadlines[value].some((deadline) => deadline > Date.now());

  const renderInventory = (selected: boolean) => {
    clock?.clearTimeout(expiryTimer);
    expiryTimer = undefined;
    const current = selected && typeof inventory === "object" ? inventory : undefined;
    const now = Date.now();
    let nextExpiry = Infinity;
    for (const key of windows) {
      const unexpired = current?.deadlines[key].filter((deadline) => deadline > now);
      if (unexpired?.length) nextExpiry = Math.min(nextExpiry, unexpired[0]);
      inventoryRows[key].textContent = unexpired === undefined ? "—" : unexpired.length === 0 ? "0" :
        `${unexpired.length}. Действуют до:\n${unexpired.map((deadline) => deadlineFormat.format(deadline)).join("\n")}`;
    }
    if (!selected) inventoryStatus.textContent = "Выберите счёт, чтобы проверить доступные сбросы.";
    else if (inventory === "failed") inventoryStatus.textContent = "Не удалось загрузить доступные сбросы.";
    else if (!current) inventoryStatus.textContent = "Загрузка доступных сбросов…";
    else if (current.pending) inventoryStatus.textContent = "Ожидается сверка предыдущей траты.";
    else if (!current.writable) inventoryStatus.textContent = "Сбросы доступны только для просмотра.";
    else inventoryStatus.textContent = "";
    if (Number.isFinite(nextExpiry)) {
      expiryTimer = clock?.setTimeout(render, Math.min(nextExpiry - now, 2_147_483_647));
    }
  };
  const render = (): void => {
    if (disposed) return;
    const state = control.snapshot();
    account.disabled = pending || state.busy;
    reload.disabled = pending || state.busy;
    plan.disabled = pending || state.busy || !state.selected;
    window.disabled = plan.disabled || typeof inventory !== "object";
    for (const button of Object.values(actions)) button.disabled = plan.disabled;
    actions.reset.disabled = plan.disabled || !canSpend(window.value);
    renderInventory(Boolean(state.selected));
    for (const input of [nativeSession, nativeCommand, nativeModel, nativeReasoning, nativeText]) input.disabled = plan.disabled;
    nativeStop.disabled = !nativeActive || nativeStopping || disposed;
    const result = resetDetails === inventoryUnavailable ? undefined : resetDetails ?? state.last;
    output.textContent = result === undefined ? "Пока нет данных." : JSON.stringify(result, null, 2);
    account.value = state.selected?.id ?? "";
  };
  const run = async (work: () => Promise<unknown>, success: string) => {
    if (pending || disposed) return;
    pending = true;
    resetDetails = undefined;
    status.textContent = "Выполняется…";
    render();
    try {
      const result = await work();
      if (!disposed) status.textContent = result === cancelled ? "Действие отменено." : success;
    } catch (error) {
      if (!disposed) {
        const message = error instanceof Error ? error.message : "Операция не подтверждена";
        status.textContent = `${message}. Повтор автоматически не выполняется. Проверьте состояние перед новой операцией.`;
      }
    } finally {
      pending = false;
      render();
    }
  };
  const refreshInventory = async (selected: NonNullable<ReturnType<ZcodeControl["snapshot"]>["selected"]>) => {
    if (disposed) return;
    inventory = "loading";
    render();
    try {
      const result = await backend.call(bindings.resetSummary, {}, { account: selected });
      if (!disposed) inventory = resetInventory(result);
      return result;
    } catch {
      if (!disposed) inventory = "failed";
    }
  };

  const load = (initial = false) => run(async () => {
    inventory = undefined;
    const state = await control.refreshAccounts();
    if (disposed) return;
    const placeholder = document.createElement("option");
    placeholder.value = "";
    placeholder.textContent = state.accounts.length ? "Выберите счёт" : "Нет доступных счетов";
    const options = state.accounts.map((value) => {
      const option = document.createElement("option");
      option.value = value.id;
      option.textContent = value.name || value.id;
      return option;
    });
    account.replaceChildren(placeholder, ...options);
    const selected = initial && state.accounts.length === 1
      ? control.select(state.accounts[0].id).selected : state.selected;
    if (selected) await refreshInventory(selected);
  }, "Список счетов обновлён.");
  const listen = (target: HTMLElement, event: string, handler: () => void) => {
    target.addEventListener(event, handler);
    listeners.push(() => target.removeEventListener(event, handler));
  };
  listen(account, "change", () => {
    if (pending || disposed || !account.value || account.value === control.snapshot().selected?.id) {
      render();
      return;
    }
    const id = account.value;
    void run(async () => {
      const selected = control.select(id).selected!;
      await refreshInventory(selected);
    }, "Счёт выбран.");
  });
  listen(window, "change", render);
  listen(reload, "click", () => { void load(); });
  listen(actions.nativeRun, "click", () => {
    if (pending || disposed || !control.snapshot().selected) return;
    const selected = control.snapshot().selected!;
    const input = { sessionId: nativeSession.value, commandId: nativeCommand.value,
      model: nativeModel.value, text: nativeText.value,
      ...(nativeReasoning.value ? { reasoningLevel: nativeReasoning.value } : {}) };
    void run(async () => {
      if (!await confirmWrite(`Отправить один ввод в CLI-сессию ${input.sessionId} для счёта ${selected.id}?`) || disposed) return cancelled;
      nativeActive = true;
      nativeStopping = false;
      nativeStatus.textContent = "Ожидается подтверждённый результат команды. Остановка относится только к этой команде.";
      render();
      try {
        return await control.nativeRun(input);
      } finally {
        nativeActive = false;
        nativeStatus.textContent = "Ожидание завершено. Проверьте результат; неизвестная команда автоматически не повторяется.";
      }
    }, "Получен терминальный результат CLI-команды и подтверждена остановка процесса.");
  });
  listen(nativeStop, "click", () => {
    if (!nativeActive || nativeStopping || disposed) return;
    nativeStopping = true;
    render();
    void control.nativeStop().then(() => {
      if (!disposed) nativeStatus.textContent = "Остановка запрошена. Ожидается терминальный результат команды.";
    }).catch(() => {
      if (!disposed) nativeStatus.textContent = "Остановка не подтверждена. Повтор автоматически не выполняется.";
    });
  });
  listen(actions.executions, "click", () => { void run(() => control.read("executionList"), "Исполнения загружены."); });
  listen(actions.billing, "click", () => { void run(() => control.read("billingStatus"), "Планы загружены."); });
  listen(actions.resets, "click", () => {
    const selected = control.snapshot().selected;
    if (!selected) return;
    void run(async () => {
      resetDetails = (await refreshInventory(selected)) ?? inventoryUnavailable;
      if (resetDetails === inventoryUnavailable) throw new Error("Не удалось проверить доступные сбросы");
    }, "Проверка доступных сбросов завершена.");
  });
  listen(actions.offers, "click", () => { void run(() => control.read("billingOffers"), "Доступные предложения загружены."); });
  listen(actions.checkin, "click", () => {
    if (pending || disposed || !control.snapshot().selected) return;
    const selected = control.snapshot().selected!;
    void run(async () => {
      if (!await confirmWrite(`Проверить предложения и запросить доступные подарочные планы для счёта ${selected.id}?`) || disposed) return cancelled;
      return control.checkin();
    }, "Ответ на check-in получен. Проверьте результат.");
  });
  listen(actions.reset, "click", () => {
    if (pending || disposed || !control.snapshot().selected) return;
    if (!isResetWindow(window.value)) {
      status.textContent = "Выберите пятичасовое или недельное окно.";
      return;
    }
    const resetWindow = window.value;
    if (!canSpend(resetWindow)) return;
    const selected = control.snapshot().selected!;
    const label = resetWindow === "FIVE_HOUR" ? "пятичасового" : "недельного";
    void run(async () => {
      if (!await confirmWrite(`Потратить один сброс ${label} лимита для счёта ${selected.id}?`) || disposed) return cancelled;
      if (!canSpend(resetWindow)) {
        render();
        throw new Error("Срок действия доступных сбросов истёк");
      }
      try {
        return await control.reset(resetWindow);
      } finally {
        await refreshInventory(selected);
      }
    }, "Ответ на сброс получен. Проверьте результат.");
  });
  listen(actions.claim, "click", () => {
    if (pending || disposed || !control.snapshot().selected) return;
    const planId = plan.value;
    if (!planId || planId.trim() !== planId || planId.length > 128 || /[\u0000-\u001f\u007f]/u.test(planId)) {
      status.textContent = "Введите точный ID плана из состояния планов.";
      return;
    }
    const selected = control.snapshot().selected!;
    void run(async () => {
      if (!await confirmWrite(`Запросить план ${planId} для счёта ${selected.id}?`) || disposed) return cancelled;
      return control.claim(planId);
    }, "Ответ на запрос плана получен. Проверьте результат.");
  });
  const resetControls: Array<{
    button: HTMLButtonElement;
    action: Parameters<ZcodeControl["resetControl"]>[0];
    confirmation: string;
  }> = [
    { button: actions.resetOpportunity, action: "opportunity", confirmation: "Запросить возможность сброса лимита" },
    { button: actions.resetReconcile, action: "reconcile", confirmation: "Сверить ожидающий сброс с историей без повторной траты" },
    { button: actions.resetAcknowledge, action: "ack", confirmation: "Отметить историю сбросов прочитанной" },
    { button: actions.resetResolve, action: "resolve",
      confirmation: "Сброс уже мог быть потрачен. Снять локальную блокировку неизвестного результата без повторной траты" },
    { button: actions.opportunityResolve, action: "opportunity.resolve",
      confirmation: "Сброс уже мог быть выдан. Снять локальную блокировку неизвестной выдачи, сохранив паузу перед новым запросом" },
  ];
  for (const entry of resetControls) {
    listen(entry.button, "click", () => {
      if (pending || disposed || !control.snapshot().selected) return;
      const selected = control.snapshot().selected!;
      void run(async () => {
        if (!await confirmWrite(`${entry.confirmation} для счёта ${selected.id}?`) || disposed) return cancelled;
        const result = await control.resetControl(entry.action);
        await refreshInventory(selected);
        return result;
      }, "Ответ получен. Проверьте состояние сбросов перед следующим действием.");
    });
  }
  render();
  return {
    ready: load(true),
    reload: () => load(),
    selection: () => pending || disposed ? undefined : control.snapshot().selected,
    dispose() {
      disposed = true;
      clock?.clearTimeout(expiryTimer);
      for (const remove of listeners) remove();
    },
  };
}
