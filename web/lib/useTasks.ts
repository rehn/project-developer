"use client";
import { useCallback, useEffect, useState } from "react";
import { api } from "@/lib/api";

export type TaskRequest = { id: number; from: string; toProject: number; to: string; body: string; createdAt: number };

/** Pending task requests that agents have queued for other projects; polled so new ones show up. */
export function useTasks() {
  const [tasks, setTasks] = useState<TaskRequest[]>([]);
  const reload = useCallback(() => api("/tasks").then(setTasks).catch(() => {}), []);
  useEffect(() => {
    reload();
    const t = setInterval(() => { if (!document.hidden) reload(); }, 10_000);
    return () => clearInterval(t);
  }, [reload]);
  return { tasks, reload };
}

export type TaskItem = TaskRequest & { status: string; result?: string; prUrl?: string; planId?: number; dependsOn?: number[]; finishedAt?: number };
export type Plan = { id: number; title: string; fromKey: string; createdAt: number; tasks: TaskItem[] };

/** Tasks that are past the approval queue (approved, done, failed, blocked, cancelled) and the plans they belong to. */
export function useTaskActivity() {
  const [handled, setHandled] = useState<TaskItem[]>([]);
  const [plans, setPlans] = useState<Plan[]>([]);
  const reload = useCallback(async () => {
    await Promise.all([
      api("/tasks?handled=1").then(setHandled).catch(() => {}),
      api("/plans").then(setPlans).catch(() => {}),
    ]);
  }, []);
  useEffect(() => {
    reload();
    const t = setInterval(() => { if (!document.hidden) reload(); }, 10_000);
    return () => clearInterval(t);
  }, [reload]);
  return { handled, plans, reload };
}
