import importlib.util
from pathlib import Path
import unittest

spec = importlib.util.spec_from_file_location('monitor', Path(__file__).with_name('monitor.py'))
monitor = importlib.util.module_from_spec(spec)
spec.loader.exec_module(monitor)


class MonitorTests(unittest.TestCase):
    core = ('owlet.core.action_changed', 'owlet.core.published', 'owlet.core.embedding')
    legacy = ('owlet.events', 'owlet.retry', 'owlet.dead') + core
    current = legacy + tuple(name + '.dead' for name in core)

    @staticmethod
    def rows(names):
        return '\n'.join(name + ' 0 0' for name in names)

    def test_core_queue_backlog_is_monitored(self):
        for names in (self.legacy, self.current):
            rows = self.rows(names)
            self.assertTrue(monitor.queues_healthy(rows))
            self.assertFalse(monitor.queues_healthy(rows.replace(
                'owlet.core.embedding 0 0', 'owlet.core.embedding 199 1')))
            self.assertFalse(monitor.queues_healthy(rows.replace('owlet.dead 0 0', 'owlet.dead 1 0')))
        self.assertFalse(monitor.queues_healthy(self.rows(self.legacy[:3])))

    def test_missing_or_nonempty_per_consumer_dead_letter_queues(self):
        rows = self.rows(self.current)
        for name in self.core:
            with self.subTest(queue=name):
                empty = name + '.dead 0 0'
                for value in ('', name + '.dead 1 0', name + '.dead 0 1'):
                    self.assertFalse(monitor.queues_healthy(rows.replace(empty, value)))

    def test_failure_and_recovery_hysteresis(self):
        state = {}
        for i in range(3):
            state, events = monitor.advance(state, {'queue': False})
            self.assertEqual(events, [{'event': 'alert', 'check': 'queue'}] if i == 2 else [])
        state, events = monitor.advance(state, {'queue': False})
        self.assertEqual(events, [])
        for i in range(3):
            state, events = monitor.advance(state, {'queue': True})
            self.assertEqual(events, [{'event': 'recovered', 'check': 'queue'}] if i == 2 else [])
        self.assertFalse(state['queue']['active'])

    def test_interrupted_streak_does_not_alert(self):
        state = {}
        for ok in (False, False, True, False, False, True):
            state, events = monitor.advance(state, {'db': ok})
            self.assertEqual(events, [])


if __name__ == '__main__':
    unittest.main()
