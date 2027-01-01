import { useCallback, useEffect, useRef, useState } from 'react';
import { getShutdownPlan, onShutdownPlanChanged, setShutdownPlan, type ShutdownPlan } from '../api';

const COUNTDOWN_MS = 1000;

/** Whether the PC shuts down when all downloads are finished. The plan is null in the browser version. */
export function useShutdownPlan(onProblem: (problem: string) => void) {
  const [plan, setPlan] = useState<ShutdownPlan | null>(null);
  const newestRequest = useRef(0);

  const readPlan = useCallback(() => {
    const request = ++newestRequest.current;
    getShutdownPlan()
      .then((next) => {
        if (request === newestRequest.current) setPlan(next);
      })
      // The next change or the next second of the countdown tries again.
      .catch(() => undefined);
  }, []);

  useEffect(() => {
    const stop = onShutdownPlanChanged(readPlan);
    readPlan(); // it may have been on before this window was opened
    return () => {
      stop();
      newestRequest.current += 1;
    };
  }, [readPlan]);

  // The seconds come from the core, which decides when the PC shuts down.
  const counting = (plan?.secondsLeft ?? 0) > 0;
  useEffect(() => {
    if (!counting) return;
    const interval = setInterval(readPlan, COUNTDOWN_MS);
    return () => clearInterval(interval);
  }, [counting, readPlan]);

  const problem = plan?.problem;
  useEffect(() => {
    if (problem) onProblem(problem);
  }, [problem, onProblem]);

  const planShutdown = useCallback(async (planned: boolean) => {
    const next = await setShutdownPlan(planned);
    newestRequest.current += 1; // answers that are still on their way do not know about this change
    setPlan(next);
  }, []);

  return { shutdownPlan: plan, planShutdown };
}
