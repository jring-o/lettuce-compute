import { describe, it, expect } from "vitest";
import type { LeafInfo, MachineCapabilities } from "@/api/client";
import { leafRuntimes, runtimeTrusted, leafRequirementItems } from "./leaf-requirements";

function makeLeaf(overrides: Partial<LeafInfo> = {}): LeafInfo {
  return {
    id: "leaf-1",
    slug: "prime",
    name: "Prime Study",
    research_area: ["mathematics"],
    task_pattern: "PARAMETER_SWEEP",
    state: "ACTIVE",
    queued_work_units: 10,
    active_volunteers: 1,
    active_hosts: 1,
    enabled: true,
    effective_weight: 100,
    ...overrides,
  };
}

function makeMachine(overrides: Partial<MachineCapabilities> = {}): MachineCapabilities {
  return {
    runtimes: ["container", "wasm"],
    has_gpu: true,
    max_memory_mb: 8192,
    container_vm_memory_mb: 0,
    memory_limited_by_vm: false,
    container_vm_cpus: 0,
    cpu_limited_by_vm: false,
    max_disk_mb: 10240,
    max_cpu_cores: 4,
    max_gpu_vram_mb: 2048,
    gpu_card_vram_mb: 4096,
    gpu_vram_pct: 50,
    gpu_vendors: ["NVIDIA"],
    gpu_compute_capabilities: ["8.6"],
    ...overrides,
  };
}

describe("leafRuntimes", () => {
  it("reads container, native and wasm from the execution spec", () => {
    expect(leafRuntimes(makeLeaf())).toEqual([]);
    expect(leafRuntimes(makeLeaf({ execution_spec: { image: "ghcr.io/x:1" } }))).toEqual(["container"]);
    expect(
      leafRuntimes(makeLeaf({ execution_spec: { binaries: { "linux-amd64": "/bin", wasm: "m.wasm" } } }))
    ).toEqual(["native", "wasm"]);
  });

  it("does not count a visualization bundle as a native binary", () => {
    expect(
      leafRuntimes({ execution_spec: { image: "lbry.science/beyblade:2.1", binaries: { viz: "https://x/viz.tar.gz" } } } as never),
    ).toEqual(["container"]);
  });

  it("does not count a wgsl shader as a native binary", () => {
    expect(leafRuntimes(makeLeaf({ execution_spec: { binaries: { wgsl: "k.wgsl", wasm: "m.wasm" } } }))).toEqual(["wasm"]);
  });
});

describe("runtimeTrusted", () => {
  it("always trusts wasm and treats unknown trust as trusted", () => {
    expect(runtimeTrusted("wasm", [])).toBe(true);
    expect(runtimeTrusted("native", null)).toBe(true);
  });

  it("matches trusted runtimes case-insensitively", () => {
    expect(runtimeTrusted("container", ["CONTAINER"])).toBe(true);
    expect(runtimeTrusted("container", ["container"])).toBe(true);
    expect(runtimeTrusted("native", ["CONTAINER"])).toBe(false);
  });
});

describe("leafRequirementItems", () => {
  it("returns nothing for a leaf without requirements", () => {
    expect(leafRequirementItems(makeLeaf(), makeMachine())).toEqual([]);
  });

  it("lists disk, RAM, cores and GPU in order with no shortfall on a capable machine", () => {
    const leaf = makeLeaf({
      execution_spec: { max_memory_mb: 7168, gpu_required: true },
      resource_requirements: { min_disk_mb: 15360, min_cpu_cores: 1, min_gpu_vram_mb: 1024, gpu_type: "NVIDIA" },
    });
    const items = leafRequirementItems(leaf, makeMachine({ max_disk_mb: 20480 }));
    expect(items.map((i) => i.label)).toEqual(["15 GiB disk", "7 GiB RAM", "1 core", "NVIDIA GPU, 1 GiB VRAM"]);
    expect(items.every((i) => i.shortfall === undefined)).toBe(true);
  });

  it("marks disk, RAM and cores the machine falls short on", () => {
    const leaf = makeLeaf({
      execution_spec: { max_memory_mb: 16384 },
      resource_requirements: { min_disk_mb: 15360, min_cpu_cores: 8 },
    });
    const items = leafRequirementItems(leaf, makeMachine());
    expect(items).toEqual([
      { key: "disk", label: "15 GiB disk", shortfall: "you allow 10 GiB" },
      { key: "memory", label: "16 GiB RAM", shortfall: "you allow 8 GiB", raiseToMb: 16384 },
      { key: "cores", label: "8 cores", shortfall: "you allow 4" },
    ]);
  });

  it("names the container engine's virtual machine when it bounds the CPU budget (TB-75)", () => {
    const leaf = makeLeaf({
      execution_spec: { image: "ghcr.io/example/grep:1" },
      resource_requirements: { min_cpu_cores: 6 },
    });
    const machine = makeMachine({ max_cpu_cores: 4, container_vm_cpus: 4, cpu_limited_by_vm: true });
    const cores = leafRequirementItems(leaf, machine).find((i) => i.key === "cores");
    expect(cores).toEqual({
      key: "cores",
      label: "6 cores",
      shortfall: "the container engine's virtual machine allows 4; it has 4 CPUs",
      vmLimited: true,
    });
    const fits = makeLeaf({
      execution_spec: { image: "ghcr.io/example/grep:1" },
      resource_requirements: { min_cpu_cores: 4 },
    });
    expect(leafRequirementItems(fits, machine).find((i) => i.key === "cores")?.shortfall).toBeUndefined();
  });

  it("shows a leaf's core range, and gates only on its minimum", () => {
    const ranged = makeLeaf({ resource_requirements: { min_cpu_cores: 2, max_cpu_cores: 4 } });
    const machine = makeMachine({ max_cpu_cores: 3, host_max_cpu_cores: 3 });
    expect(leafRequirementItems(ranged, machine).find((i) => i.key === "cores")).toEqual({
      key: "cores",
      label: "2–4 cores",
    });
    const fixed = makeLeaf({ resource_requirements: { min_cpu_cores: 1, max_cpu_cores: 1 } });
    expect(leafRequirementItems(fixed, machine).find((i) => i.key === "cores")?.label).toBe("1 core");
  });

  it("treats a budget the daemon reports as 0 as unknown, not as a shortfall", () => {
    const leaf = makeLeaf({ resource_requirements: { min_disk_mb: 15360, min_cpu_cores: 8 } });
    const items = leafRequirementItems(leaf, makeMachine({ max_disk_mb: 0, max_cpu_cores: 0 }));
    expect(items.every((i) => i.shortfall === undefined)).toBe(true);
  });

  it("marks nothing when the machine is not loaded yet", () => {
    const leaf = makeLeaf({ resource_requirements: { min_disk_mb: 999999 } });
    expect(leafRequirementItems(leaf, null)[0].shortfall).toBeUndefined();
  });

  it("compares VRAM against the allowance and explains where it comes from", () => {
    const leaf = makeLeaf({
      execution_spec: { gpu_required: true },
      resource_requirements: { min_gpu_vram_mb: 3072 },
    });
    const [gpu] = leafRequirementItems(leaf, makeMachine());
    expect(gpu.label).toBe("a GPU, 3 GiB VRAM");
    expect(gpu.shortfall).toBe("your allowance is 2 GiB (50% of a 4 GiB card)");
  });

  it("says when the card itself is too small", () => {
    const leaf = makeLeaf({
      execution_spec: { gpu_required: true },
      resource_requirements: { min_gpu_vram_mb: 8192 },
    });
    const [gpu] = leafRequirementItems(leaf, makeMachine());
    expect(gpu.shortfall).toBe("your 4 GiB card is too small whatever percentage you allow");
  });

  it("reports a missing GPU before anything else", () => {
    const leaf = makeLeaf({
      resource_requirements: { gpu_required: true, min_gpu_vram_mb: 1 },
    });
    const [gpu] = leafRequirementItems(leaf, makeMachine({ has_gpu: false }));
    expect(gpu.shortfall).toBe("no GPU detected or enabled");
  });

  it("checks the vendor with either flag and ignores ANY on older daemons", () => {
    const amd = makeMachine({ gpu_vendors: ["AMD"] });
    const specFlag = makeLeaf({
      execution_spec: { gpu_required: true },
      resource_requirements: { gpu_type: "NVIDIA" },
    });
    expect(leafRequirementItems(specFlag, amd)[0].shortfall).toBe("yours is AMD");

    const rrFlagOnly = makeLeaf({ resource_requirements: { gpu_required: true, gpu_type: "NVIDIA" } });
    expect(leafRequirementItems(rrFlagOnly, amd)[0].shortfall).toBe("yours is AMD");

    const any = makeLeaf({ execution_spec: { gpu_required: true }, resource_requirements: { gpu_type: "ANY" } });
    expect(leafRequirementItems(any, amd)[0]).toEqual({ key: "gpu", label: "a GPU" });
  });

  it("checks compute capability with either flag on older daemons", () => {
    const machine = makeMachine({ gpu_compute_capabilities: ["7.5"] });
    const leaf = makeLeaf({
      resource_requirements: { gpu_required: true, gpu_compute_capability: "8.6" },
    });
    const [gpu] = leafRequirementItems(leaf, machine);
    expect(gpu.label).toBe("a GPU, compute capability 8.6");
    expect(gpu.shortfall).toBe("yours is 7.5");

    const specOnly = makeLeaf({
      execution_spec: { gpu_required: true },
      resource_requirements: { gpu_compute_capability: "8.6" },
    });
    expect(leafRequirementItems(specOnly, machine)[0].shortfall).toBe("yours is 7.5");
  });
});

describe("per-card GPU requirements", () => {
  const leaf = makeLeaf({
    execution_spec: { image: "example.test/model:1", gpu_type: " nViDiA " },
    resource_requirements: { gpu_required: true, gpu_type: "ANY", min_gpu_vram_mb: 8192, gpu_compute_capability: "8.6" },
  });
  const card = {
    vendor: "nvidia", vram_mb: 16384, max_vram_pct: 50,
    compute_capability: "8.6", supported_runtimes: ["CONTAINER"],
  };
  const small = { ...card, vram_mb: 4096, max_vram_pct: 100 };
  function machine(...cards: (typeof card)[]) {
    return makeMachine({
      max_gpu_vram_mb: 16384, gpu_card_vram_mb: 16384, gpu_vram_pct: 100,
      gpu_vendors: ["AMD", "NVIDIA"], gpu_compute_capabilities: ["7.5", "8.6"], gpu_cards: cards,
    });
  }

  it.each<[string, typeof card]>([
    ["vendor", { ...card, vendor: "AMD" }],
    ["capability", { ...card, compute_capability: "7.5" }],
    ["runtime", { ...card, supported_runtimes: ["NATIVE"] }],
  ])("cannot combine the %s of a small card with another card's memory", (_, other) => {
    const [gpu] = leafRequirementItems(leaf, machine(small, other));
    expect(gpu.label).toBe("NVIDIA GPU, 8 GiB VRAM, compute capability 8.6");
    expect(gpu.shortfall).toContain("4 GiB card is too small");
  });

  it("compares the allowed percentage of a compatible card and accepts an exact fit", () => {
    const limited = { ...card, max_vram_pct: 25 };
    const wrongVendor = { ...card, vendor: "amd", max_vram_pct: 100 };
    expect(leafRequirementItems(leaf, machine(wrongVendor, limited))[0].shortfall)
      .toBe("your allowance is 4 GiB (25% of a 16 GiB card)");
    expect(leafRequirementItems(leaf, machine(limited, card))[0].shortfall).toBeUndefined();
  });

  it("does not fall back to aggregate figures for empty, disabled, or unsupported cards", () => {
    expect(leafRequirementItems(leaf, machine())[0].shortfall).toBe("no GPU detected or enabled");
    for (const other of [
      { max_vram_pct: 0 }, { max_vram_pct: 101 }, { supported_runtimes: [] }, { compute_capability: "" },
    ]) {
      expect(leafRequirementItems(leaf, machine({ ...card, ...other }))[0].shortfall).toContain("container");
    }
  });

  it("treats fractional allowances rounded down to zero as a real limit", () => {
    const tiny = makeLeaf({
      execution_spec: { gpu_required: true, image: "example.test/a:1" },
      resource_requirements: { min_gpu_vram_mb: 1 },
    });
    expect(leafRequirementItems(tiny, machine({ ...card, vram_mb: 1 }))[0].shortfall).toContain("0 MiB");
    expect(leafRequirementItems(tiny, makeMachine({ max_gpu_vram_mb: 0 }))[0].shortfall).toBeUndefined();
  });

  it("checks the runtime and capability for an execution-only request and accepts Metal on Apple", () => {
    const native = makeLeaf({
      execution_spec: { gpu_required: true, gpu_type: " Metal ", binaries: { "darwin-arm64": "/bin" } },
      resource_requirements: { gpu_compute_capability: "8.6" },
    });
    const apple = { ...card, vendor: "APPLE", supported_runtimes: ["native"] };
    expect(leafRequirementItems(native, machine(apple))[0].shortfall).toBeUndefined();
    expect(leafRequirementItems(native, machine({ ...apple, compute_capability: "" }))[0].shortfall).toBeDefined();
    expect(leafRequirementItems(native, machine({ ...apple, supported_runtimes: ["CONTAINER"] }))[0].shortfall)
      .toContain("native");
    const wasm = makeLeaf({ execution_spec: { gpu_required: true, binaries: { wasm: "a.wasm" } } });
    expect(leafRequirementItems(wasm, machine(apple))[0].shortfall).toContain("wasm");
    expect(leafRequirementItems(makeLeaf({ execution_spec: { gpu_required: true, gpu_type: "any" } }), machine(apple))[0])
      .toEqual({ key: "gpu", label: "a GPU" });
  });
});

// TB-66: the tester's Mac mini — three GREP leaves declaring 7000 MB, the
// Memory slider set to the stop that read the same "6.8 GB" as the card
// (6912 MB), and the head refusing every poll on `7000 <= 6912`.
describe("TB-66: a shortfall's two figures never round to the same label", () => {
  it("prints a 7000 MiB requirement and a 6912 MiB allowance in MiB, and names the stop that clears it", () => {
    const leaf = makeLeaf({ execution_spec: { max_memory_mb: 7000 } });
    const [memory] = leafRequirementItems(leaf, makeMachine({ max_memory_mb: 6912 }));
    expect(memory).toEqual({
      key: "memory",
      label: "7000 MiB RAM",
      shortfall: "you allow 6912 MiB",
      raiseToMb: 7168,
    });
  });

  it("keeps whole-gigabyte figures short and still names the stop", () => {
    const leaf = makeLeaf({ execution_spec: { max_memory_mb: 16384 } });
    const [memory] = leafRequirementItems(leaf, makeMachine({ max_memory_mb: 8192 }));
    expect(memory).toEqual({
      key: "memory",
      label: "16 GiB RAM",
      shortfall: "you allow 8 GiB",
      raiseToMb: 16384,
    });
  });

  it("names no stop when the machine is not short", () => {
    const leaf = makeLeaf({ execution_spec: { max_memory_mb: 7000 } });
    const [memory] = leafRequirementItems(leaf, makeMachine({ max_memory_mb: 7168 }));
    expect(memory).toEqual({ key: "memory", label: "6.8 GiB RAM" });
  });

  it("applies the same rule to disk and VRAM", () => {
    const leaf = makeLeaf({
      execution_spec: { gpu_required: true },
      resource_requirements: { min_disk_mb: 15000, min_gpu_vram_mb: 2100 },
    });
    const [disk, gpu] = leafRequirementItems(
      leaf,
      makeMachine({ max_disk_mb: 14336, max_gpu_vram_mb: 2048, gpu_card_vram_mb: 4096, gpu_vram_pct: 50 })
    );
    expect(disk).toEqual({ key: "disk", label: "15000 MiB disk", shortfall: "you allow 14336 MiB" });
    expect(gpu).toEqual({
      key: "gpu",
      label: "a GPU, 2100 MiB VRAM",
      shortfall: "your allowance is 2048 MiB (50% of a 4 GiB card)",
    });

    const tooSmallCard = leafRequirementItems(
      makeLeaf({ execution_spec: { gpu_required: true }, resource_requirements: { min_gpu_vram_mb: 4200 } }),
      makeMachine({ gpu_card_vram_mb: 4096 })
    )[0];
    expect(tooSmallCard.label).toBe("a GPU, 4200 MiB VRAM");
    expect(tooSmallCard.shortfall).toBe("your 4096 MiB card is too small whatever percentage you allow");
  });
});

describe("TB-63: the container engine's virtual machine bounds memory", () => {
  // The tester's Mac: 8192 MB allowed in Settings, a 2 GiB Podman machine, so
  // 1536 MB for container work. The card used to say "you allow 8 GB" beside a
  // 7000 MB leaf the machine killed at model load, and TB-66's raise button
  // would have offered a slider stop that changes nothing.
  const vmMachine = () =>
    makeMachine({ max_memory_mb: 1536, container_vm_memory_mb: 2048, memory_limited_by_vm: true });

  it("names the machine and its size instead of the allowance, and offers no slider stop", () => {
    const leaf = makeLeaf({ execution_spec: { image: "ghcr.io/example/grep:1.2", max_memory_mb: 7000 } });
    const memory = leafRequirementItems(leaf, vmMachine()).find((i) => i.key === "memory");
    expect(memory).toEqual({
      key: "memory",
      label: "7000 MiB RAM",
      shortfall: "the container engine's virtual machine allows 1536 MiB; it has 2048 MiB",
      vmLimited: true,
    });
    expect(memory?.raiseToMb).toBeUndefined();
  });

  it("prints all three figures in GiB when none would round", () => {
    const machine = makeMachine({
      max_memory_mb: 3072,
      container_vm_memory_mb: 4096,
      memory_limited_by_vm: true,
    });
    const leaf = makeLeaf({ execution_spec: { image: "ghcr.io/example/grep:1.2", max_memory_mb: 8192 } });
    const memory = leafRequirementItems(leaf, machine).find((i) => i.key === "memory");
    expect(memory?.label).toBe("8 GiB RAM");
    expect(memory?.shortfall).toBe("the container engine's virtual machine allows 3 GiB; it has 4 GiB");
  });

  it("marks nothing when the leaf fits the machine's budget", () => {
    const leaf = makeLeaf({ execution_spec: { max_memory_mb: 1024 } });
    const memory = leafRequirementItems(leaf, vmMachine()).find((i) => i.key === "memory");
    expect(memory).toEqual({ key: "memory", label: "1 GiB RAM" });
  });

  it("keeps the allowance wording and the slider stop when the machine is not the bound", () => {
    const machine = makeMachine({ max_memory_mb: 6912, container_vm_memory_mb: 8192 });
    const leaf = makeLeaf({ execution_spec: { max_memory_mb: 7000 } });
    const memory = leafRequirementItems(leaf, machine).find((i) => i.key === "memory");
    expect(memory).toEqual({
      key: "memory",
      label: "7000 MiB RAM",
      shortfall: "you allow 6912 MiB",
      raiseToMb: 7168,
    });
  });
});

describe("TB-85: native and WebAssembly work is not bounded by the container engine's virtual machine", () => {
  // The tester's Mac mini: 1024 MB and 4 cores allowed in Settings, a Podman
  // machine that gives container work 768 MB and 2 CPUs. A native leaf runs on
  // the machine itself; the card used to hold it to the machine's figures.
  const mini = () =>
    makeMachine({
      max_memory_mb: 768,
      host_max_memory_mb: 1024,
      container_vm_memory_mb: 1280,
      memory_limited_by_vm: true,
      max_cpu_cores: 2,
      host_max_cpu_cores: 4,
      container_vm_cpus: 2,
      cpu_limited_by_vm: true,
    });

  it("marks nothing short for a native leaf that fits the allowance but not the virtual machine", () => {
    const leaf = makeLeaf({
      execution_spec: { binaries: { "darwin-arm64": "https://example.org/bb" }, max_memory_mb: 900 },
      resource_requirements: { min_cpu_cores: 3 },
    });
    const items = leafRequirementItems(leaf, mini());
    expect(items.map((i) => i.key)).toEqual(["memory", "cores"]);
    expect(items.every((i) => i.shortfall === undefined)).toBe(true);
  });

  it("still names the virtual machine for a container leaf of the same size", () => {
    const leaf = makeLeaf({
      execution_spec: { image: "ghcr.io/example/bb:1", max_memory_mb: 900 },
      resource_requirements: { min_cpu_cores: 3 },
    });
    const items = leafRequirementItems(leaf, mini());
    expect(items.find((i) => i.key === "memory")).toMatchObject({ vmLimited: true });
    expect(items.find((i) => i.key === "cores")).toMatchObject({ vmLimited: true });
  });

  it("offers the allowance raise for a native leaf above the allowance", () => {
    const leaf = makeLeaf({
      execution_spec: { binaries: { "darwin-arm64": "https://example.org/bb" }, max_memory_mb: 2048 },
      resource_requirements: { min_cpu_cores: 6 },
    });
    const items = leafRequirementItems(leaf, mini());
    expect(items.find((i) => i.key === "memory")).toEqual({
      key: "memory",
      label: "2 GiB RAM",
      shortfall: "you allow 1 GiB",
      raiseToMb: 2048,
    });
    expect(items.find((i) => i.key === "cores")).toEqual({ key: "cores", label: "6 cores", shortfall: "you allow 4" });
  });
});
