(() => {
  "use strict";

  const csrfToken = document.querySelector('meta[name="csrf-token"]')?.content ?? "";
  const byId = (id) => document.getElementById(id);
  const explorerBase = "https://sepolia.etherscan.io/tx/";
  let loading = false;
  let historical = false;
  let pageLoading = false;
  let activating = false;
  let pageCursor = null;
  let lastSnapshot = null;

  function setText(id, value) {
    const node = byId(id);
    if (node) node.textContent = value == null ? "—" : String(value);
  }

  function formatEther(wei) {
    if (typeof wei !== "string" || !/^\d+$/.test(wei)) return "—";
    const value = BigInt(wei);
    const unit = 1000000000000000000n;
    const whole = value / unit;
    const fraction = (value % unit).toString().padStart(18, "0").replace(/0+$/, "");
    return fraction ? `${whole}.${fraction} ETH` : `${whole} ETH`;
  }

  function renderDeposits(items) {
    const body = byId("deposits-body");
    body.replaceChildren();

    if (items.length === 0) {
      const row = document.createElement("tr");
      const cell = document.createElement("td");
      cell.colSpan = 4;
      cell.className = "empty-state";
      cell.textContent = "Поступлений пока нет";
      row.append(cell);
      body.append(row);
      return;
    }
    for (const item of items) {
      const row = document.createElement("tr");
      const txCell = document.createElement("td");
      const hash = typeof item.txHash === "string" && /^0x[0-9a-fA-F]{64}$/.test(item.txHash) ? item.txHash : "";
      if (hash) {
        const link = document.createElement("a");
        link.href = explorerBase + hash;
        link.target = "_blank";
        link.rel = "noopener noreferrer";
        link.textContent = `${hash.slice(0, 10)}…${hash.slice(-8)}`;
        txCell.append(link);
      } else {
        txCell.textContent = "Недоступно";
      }
      const blockCell = document.createElement("td");
      blockCell.textContent = item.blockNumber ?? "—";
      const amountCell = document.createElement("td");
      amountCell.textContent = formatEther(item.amountWei);
      const accountCell = document.createElement("td");
      accountCell.textContent = item.creditAccount === "LIABILITY_CLIENT" ? "Клиент" : "Нераспознанное";
      if (item.reason) accountCell.textContent += ` · ${item.reason}`;
      row.append(txCell, blockCell, amountCell, accountCell);
      body.append(row);
    }
  }

  function render(snapshot) {
    const scanner = snapshot.scanner ?? {};
    const balances = snapshot.balances ?? {};
    const order = snapshot.activeOrder;
    setText("receiver-address", scanner.recipient ?? "—");
    setText("cursor-height", scanner.cursorHeight ?? "—");
    setText("anchor-height", scanner.anchorHeight ?? "—");
    setText("sync-state", scanner.status ?? "—");
    setText("client-balance", formatEther(balances.clientWei ?? "0"));
    setText("unrecognized-balance", formatEther(balances.unrecognizedWei ?? "0"));
    setText("asset-balance", formatEther(balances.assetDebitWei ?? "0"));
    lastSnapshot = snapshot;
    const age = Date.now() - Date.parse(scanner.updatedAt);
    const ready = scanner.status === "READY" && Number.isFinite(age) && age >= -30000 && age <= 180000;
    const badge = byId("scanner-badge");
    badge.textContent = ready ? "Синхронизирован" : scanner.status === "HALTED" ? "Остановлен: проверка целостности" : "Ожидание / деградация";
    badge.className = `badge ${ready ? "badge-good" : scanner.status === "HALTED" ? "badge-bad" : "badge-muted"}`;
    const integrity = byId("integrity-error");
    integrity.hidden = !scanner.integrityError;
    integrity.textContent = scanner.integrityError ? `Integrity halt: ${scanner.integrityError}` : "";
    const activate = byId("activate-order");
    if (order) {
      setText("order-status", "Поручение активно");
      setText("order-description", `Сумма 0.01 ETH · activation block ${order.activationHeight}`);
      activate.disabled = true;
      activate.textContent = "Ожидаем поступление";
    } else {
      const lastOrder = Array.isArray(snapshot.orders) ? snapshot.orders[0] : null;
      if (lastOrder?.state === "CLOSED") {
        setText("order-status", "Последнее поручение закрыто");
        setText("order-description", "Следующее поступление без нового поручения попадёт на счёт нераспознанных.");
      } else {
        setText("order-status", "Нет активного поручения");
        setText("order-description", "Активируйте поручение перед первым переводом 0.01 ETH.");
      }
      activate.disabled = !ready || activating;
      activate.textContent = "Активировать поручение";
    }
    setText("deposit-count", snapshot.totalDeposits ?? "—");
    if (!historical) showPage(snapshot.deposits, snapshot.depositPage);
    setText("last-updated", `Обновлено ${new Date().toLocaleTimeString()}`);
    byId("copy-address").disabled = !scanner.recipient;
  }

  async function refresh() {
    if (loading) return;
    loading = true;
    try {
      const response = await fetch("/api/v1/state", { cache: "no-store", headers: { Accept: "application/json" } });
      if (!response.ok) throw new Error("Не удалось получить состояние ledger");
      render(await response.json());
    } catch (error) {
      setText("action-message", error.message || "Связь с сервисом потеряна");
      byId("scanner-badge").textContent = "Нет связи";
      byId("scanner-badge").className = "badge badge-bad";
      byId("activate-order").disabled = true;
    } finally {
      loading = false;
    }
  }

  async function activateOrder() {
    const button = byId("activate-order");
    if (activating) return;
    activating = true;
    button.disabled = true;
    setText("action-message", "Проверяем актуальный head Sepolia и активируем поручение…");
    let key = sessionStorage.getItem("ledger-order-idempotency-key");
    if (!key) {
      key = crypto.randomUUID();
      sessionStorage.setItem("ledger-order-idempotency-key", key);
    }
    try {
      const response = await fetch("/api/v1/orders", {
        method: "POST",
        headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken, "Idempotency-Key": key, Accept: "application/json" },
        body: "{}",
        cache: "no-store",
      });
      const result = await response.json();
      if (!response.ok) throw new Error(result.error || "Не удалось активировать поручение");
      sessionStorage.removeItem("ledger-order-idempotency-key");
      setText("action-message", `${result.replayed ? "Повторно подтверждено" : "Поручение активировано"}. Activation block: ${result.activationHeight}. Теперь можно отправить ровно 0.01 ETH.`);
    } catch (error) {
      setText("action-message", error.message || "Ошибка активации; повтор с тем же idempotency key безопасен");
    } finally {
      activating = false;
      await refresh();
    }
  }

  function showPage(items, page) {
    renderDeposits(Array.isArray(items) ? items : []);
    pageCursor = page?.hasMore ? page : null;
    byId("deposits-older").disabled = !pageCursor || pageLoading;
    byId("deposits-newest").disabled = !historical || pageLoading;
  }

  byId("deposits-older").addEventListener("click", async () => {
    if (!pageCursor || pageLoading) return;
    const params = new URLSearchParams({beforeBlock: pageCursor.nextBeforeBlock, beforeIndex: String(pageCursor.nextBeforeIndex)});
    pageLoading = true;
    byId("deposits-older").disabled = true;
    byId("deposits-newest").disabled = true;
    try {
      const response = await fetch(`/api/v1/deposits?${params}`, {cache:"no-store"});
      if (!response.ok) throw new Error("История временно недоступна");
      const page = await response.json();
      historical = true;
      showPage(page.items, page);
    } catch (error) {
      setText("action-message", error.message);
    } finally {
      pageLoading = false;
      byId("deposits-older").disabled = !pageCursor;
      byId("deposits-newest").disabled = !historical;
    }
  });
  byId("deposits-newest").addEventListener("click", () => {
    if (pageLoading) return;
    historical = false;
    if (lastSnapshot) showPage(lastSnapshot.deposits, lastSnapshot.depositPage);
    refresh();
  });

  byId("activate-order").addEventListener("click", activateOrder);
  byId("copy-address").addEventListener("click", async () => {
    const address = byId("receiver-address").textContent;
    try {
      await navigator.clipboard.writeText(address);
      setText("action-message", "Адрес скопирован");
    } catch {
      setText("action-message", "Не удалось скопировать адрес; выделите его вручную");
    }
  });
  refresh();
  window.setInterval(refresh, 5000);
})();
